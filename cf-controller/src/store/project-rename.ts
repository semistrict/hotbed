import { clone } from "@bufbuild/protobuf";
import {
	BaseFreshenSchema,
	BaseSchema,
	BenchmarkRunSchema,
	BenchmarkSummarySchema,
	BoardEventSchema,
	BoardMessageSchema,
	FailureWatchSchema,
	FinishedCommandSchema,
	MemorySchema,
	PersistentAgentSchema,
	QuestionSchema,
	RepoSchema,
	ReviewSchema,
	ScheduledCommandSchema,
	SharedBaseSchema,
	SkillSchema,
	WorkspaceCaptureSchema,
	WorkspaceSnapshotSchema,
	type Project,
	type Repo,
	type Stamp,
} from "../gen/hotbed/v1/hotbed_pb.ts";
import { PROJECT_NAME_RE, REPO_ID_RE } from "../context.ts";
import { ErrorCode, hotbedError } from "../errors.ts";
import { canonicalRemote, validateRepoURL } from "../gitops.ts";
import { num, str } from "../sql-values.ts";
import { marshal, unmarshal, type SqlKernel } from "./kernel.ts";
import type { ProjectStore } from "./projects.ts";
import { skillUri } from "./skills.ts";

export interface RenameProjectInput {
	name: string;
	newName: string;
	repoId?: string;
	newRepoId?: string;
	newRepoUrl?: string;
	noAlias?: boolean;
	mergeEmpty?: boolean;
	by: Stamp;
	allowLocalRepos: boolean;
}

function countQuery(sql: SqlKernel, query: string, ...args: unknown[]): number {
	const row = sql.exec(query, ...args).one();
	return num(row?.c ?? 0);
}

/**
 * Returns non-empty reasons preventing `targetProj` from being absorbed as an
 * empty auto-created stub project during `RenameProject --merge-empty`.
 */
function targetProjectNonEmptyReasons(
	sql: SqlKernel,
	targetPid: number,
	targetProj: Project,
	allowedRemote: string,
): string[] {
	const reasons: string[] = [];
	const extraRepos = targetProj.repos.filter((r) => r !== allowedRemote);
	if (extraRepos.length > 0) reasons.push(`repos: ${extraRepos.join(", ")}`);
	if (targetProj.steps.length > 0) reasons.push(`${targetProj.steps.length} setup step(s)`);
	const liveSessions = countQuery(
		sql,
		"SELECT COUNT(*) AS c FROM sessions WHERE project_id = ? AND ended_at IS NULL",
		targetPid,
	);
	if (liveSessions > 0) reasons.push(`${liveSessions} live session(s)`);
	const boardMsgs = countQuery(
		sql,
		"SELECT COUNT(*) AS c FROM board_messages WHERE project_id = ?",
		targetPid,
	);
	if (boardMsgs > 0) reasons.push(`${boardMsgs} board message(s)`);
	const mems = countQuery(
		sql,
		"SELECT COUNT(*) AS c FROM memories WHERE project_id = ?",
		targetPid,
	);
	if (mems > 0) reasons.push(`${mems} memory(ies)`);
	const skills = countQuery(
		sql,
		"SELECT COUNT(*) AS c FROM skills WHERE project_id = ?",
		targetPid,
	);
	if (skills > 0) reasons.push(`${skills} skill(s)`);
	const questions = countQuery(
		sql,
		"SELECT COUNT(*) AS c FROM questions WHERE project_id = ?",
		targetPid,
	);
	if (questions > 0) reasons.push(`${questions} question(s)`);
	const schedules = countQuery(
		sql,
		"SELECT COUNT(*) AS c FROM schedules WHERE project_id = ?",
		targetPid,
	);
	if (schedules > 0) reasons.push(`${schedules} schedule(s)`);
	const reviews = countQuery(
		sql,
		"SELECT COUNT(*) AS c FROM reviews WHERE project_id = ?",
		targetPid,
	);
	if (reviews > 0) reasons.push(`${reviews} review(s)`);
	const benches = countQuery(
		sql,
		"SELECT COUNT(*) AS c FROM benchmarks WHERE project_id = ?",
		targetPid,
	);
	if (benches > 0) reasons.push(`${benches} benchmark(s)`);
	const agents = countQuery(
		sql,
		"SELECT COUNT(*) AS c FROM persistent_agents WHERE project_id = ?",
		targetPid,
	);
	if (agents > 0) reasons.push(`${agents} persistent agent(s)`);
	const bases = countQuery(
		sql,
		"SELECT COUNT(*) AS c FROM shared_bases WHERE project = ?",
		targetProj.name,
	);
	if (bases > 0) reasons.push(`${bases} shared base(s)`);
	const snaps = countQuery(
		sql,
		"SELECT COUNT(*) AS c FROM workspace_snapshots WHERE project = ?",
		targetProj.name,
	);
	if (snaps > 0) reasons.push(`${snaps} snapshot(s)`);
	const caps = countQuery(
		sql,
		"SELECT COUNT(*) AS c FROM workspace_captures WHERE project = ?",
		targetProj.name,
	);
	if (caps > 0) reasons.push(`${caps} capture(s)`);
	const ciRuns = countQuery(
		sql,
		"SELECT COUNT(*) AS c FROM ci_runs WHERE project = ?",
		targetProj.name,
	);
	if (ciRuns > 0) reasons.push(`${ciRuns} CI run(s)`);
	const ciWf = countQuery(
		sql,
		"SELECT COUNT(*) AS c FROM ci_workflows WHERE project = ?",
		targetProj.name,
	);
	if (ciWf > 0) reasons.push(`${ciWf} CI workflow(s)`);
	const watches = countQuery(
		sql,
		"SELECT COUNT(*) AS c FROM failure_watches WHERE project = ?",
		targetProj.name,
	);
	if (watches > 0) reasons.push(`${watches} failure watch(es)`);
	return reasons;
}

function remapRecordKey<T>(map: Record<string, T>, oldKey: string, newKey: string): boolean {
	if (!oldKey || !newKey || oldKey === newKey) return false;
	if (!Object.prototype.hasOwnProperty.call(map, oldKey)) return false;
	if (!Object.prototype.hasOwnProperty.call(map, newKey)) {
		map[newKey] = map[oldKey];
	}
	delete map[oldKey];
	return true;
}

function githubOwnerRepoFromRemote(canonRemote: string): string {
	const prefix = "github.com/";
	if (!canonRemote.startsWith(prefix)) return "";
	const rest = canonRemote.slice(prefix.length);
	const parts = rest.split("/").filter(Boolean);
	return parts.length === 2 ? `${parts[0]}/${parts[1]}` : "";
}

function addUniqueSorted(existing: readonly string[], add: string, remove?: string): string[] {
	const set = new Set<string>(existing);
	if (remove) set.delete(remove);
	if (add) set.add(add);
	return [...set].sort();
}

/**
 * Atomically renames a project (and optionally one of its repos + git remote URL)
 * across all controller SQLite tables, preserving board threads/tasks, memories,
 * skills, history, schedules, reviews, questions, sessions, CI runs/workflows,
 * benchmarks, and warm shared_bases without forcing a rebuild.
 *
 * By default (`!noAlias`), records the old project name in `project_aliases` and
 * the old canonical remote in `project_repo_aliases` (plus `Repo.aliasIds` and
 * `Repo.aliasUrls`) so existing checkouts, scripts, and active workspaces keep
 * resolving cleanly.
 */
export function renameProjectTx(
	sql: SqlKernel,
	projects: ProjectStore,
	input: RenameProjectInput,
): Project {
	const rawOld = input.name.trim();
	const newName = input.newName.trim();
	if (!PROJECT_NAME_RE.test(newName)) {
		throw hotbedError(
			ErrorCode.InvalidArgs,
			`project name "${newName}" must be lowercase letters, digits and dashes, at most 40`,
		);
	}

	const oldProj = projects.get(rawOld);
	const oldName = oldProj.name;
	const pid = projects.idByName(oldName);
	const noAlias = Boolean(input.noAlias);
	const mergeEmpty = Boolean(input.mergeEmpty);
	const wantRepoRename = Boolean(
		input.repoId?.trim() || input.newRepoId?.trim() || input.newRepoUrl?.trim(),
	);

	let oldRepo: Repo | undefined;
	let newRepoId = "";
	let newRepoUrl = "";
	let oldRemote = "";
	let newRemote = "";
	const allRepos = wantRepoRename ? projects.listRepos() : [];
	if (wantRepoRename) {
		const projRemotes = new Set([...oldProj.repos, ...oldProj.repoAliases]);
		const projRepos = allRepos.filter((r) => projRemotes.has(canonicalRemote(r.url)));
		const reqRepo = input.repoId?.trim() ?? "";
		if (reqRepo) {
			oldRepo = projRepos.find((r) => r.id === reqRepo || r.aliasIds.includes(reqRepo));
			if (!oldRepo) {
				throw hotbedError(
					ErrorCode.NotFound,
					`project ${oldName} holds no registered repo ${reqRepo}`,
				).withSuggestion(`hotbed repo ls -p ${oldName}`);
			}
		} else {
			oldRepo =
				projRepos.find((r) => r.id === oldName || r.aliasIds.includes(oldName)) ??
				(projRepos.length === 1 ? projRepos[0] : undefined);
			if (!oldRepo) {
				throw hotbedError(
					ErrorCode.InvalidArgs,
					`project ${oldName} has ${projRepos.length} registered repos; pass --repo to pick which one to rename`,
				).withSuggestion(`hotbed repo ls -p ${oldName}`);
			}
		}
		newRepoId = input.newRepoId?.trim() || newName;
		if (!REPO_ID_RE.test(newRepoId)) {
			throw hotbedError(
				ErrorCode.InvalidArgs,
				`repo name "${newRepoId}" must be lowercase letters, digits and dashes`,
			);
		}
		newRepoUrl = input.newRepoUrl?.trim() || oldRepo.url;
		validateRepoURL(newRepoUrl, input.allowLocalRepos);
		oldRemote = canonicalRemote(oldRepo.url);
		newRemote = canonicalRemote(newRepoUrl);
	}

	let absorbTargetPid: number | undefined;
	let absorbStubRepoId = "";
	const targetPid = projects.tryIdByName(newName);
	if (targetPid !== undefined && targetPid !== pid) {
		const holder = projects.get(newName);
		if (holder.name !== newName) {
			throw hotbedError(
				ErrorCode.Conflict,
				`${newName} is already an alias for project ${holder.name}`,
			).withSuggestion("hotbed project ls");
		}
		const reasons = targetProjectNonEmptyReasons(sql, targetPid, holder, newRemote);
		if (!mergeEmpty) {
			const suggestion =
				reasons.length === 0
					? `project ${newName} is an empty stub; re-run with --merge-empty to absorb it`
					: "hotbed project ls";
			throw hotbedError(ErrorCode.Conflict, `project ${newName} already exists`).withSuggestion(
				suggestion,
			);
		}
		if (reasons.length > 0) {
			throw hotbedError(
				ErrorCode.Conflict,
				`cannot --merge-empty into ${newName}: target project is not empty (${reasons.join(", ")})`,
			).withSuggestion(`hotbed project show ${newName}`);
		}
		absorbTargetPid = targetPid;
	}

	if (wantRepoRename && oldRepo) {
		const collideRepo = allRepos.find((r) => r.id === newRepoId && r.id !== oldRepo!.id);
		if (collideRepo) {
			const collideRemote = canonicalRemote(collideRepo.url);
			const collideHolders = projects
				.holding(collideRemote)
				.filter(
					(p) => p.name !== oldName && !(absorbTargetPid !== undefined && p.name === newName),
				);
			if (mergeEmpty && collideRemote === newRemote && collideHolders.length === 0) {
				absorbStubRepoId = collideRepo.id;
			} else {
				throw hotbedError(
					ErrorCode.Conflict,
					`repo ${newRepoId} already exists (${collideRepo.url})`,
				).withSuggestion("pass --new-repo with a free repo name, or check `hotbed repo ls`");
			}
		}
		if (newRemote && newRemote !== oldRemote) {
			const otherHolders = projects
				.holding(newRemote)
				.filter((p) => p.name !== oldName && !(absorbTargetPid !== undefined && p.name === newName))
				.map((p) => p.name);
			if (otherHolders.length > 0) {
				throw hotbedError(
					ErrorCode.Conflict,
					`${newRemote} is already held by project ${otherHolders.join(", ")}`,
				).withSuggestion(`hotbed project show ${otherHolders[0]}`);
			}
		}
	}

	const oldRepoId = oldRepo?.id ?? "";
	const projectRenamed = newName !== oldName;
	const repoIdRenamed = Boolean(oldRepo && newRepoId !== oldRepoId);
	const repoUrlChanged = Boolean(oldRepo && newRepoUrl !== oldRepo.url);
	const remoteChanged = Boolean(oldRepo && newRemote && newRemote !== oldRemote);
	const oldGithubRepo = githubOwnerRepoFromRemote(oldRemote);
	const newGithubRepo = githubOwnerRepoFromRemote(newRemote);
	const githubRepoChanged = Boolean(
		oldGithubRepo && newGithubRepo && oldGithubRepo !== newGithubRepo,
	);

	if (!projectRenamed && !repoIdRenamed && !repoUrlChanged) {
		return oldProj;
	}

	const nowMs = Number(input.by.at);
	const recordChange = (what: string, repo: string) => {
		sql.exec(
			"INSERT INTO project_changes (project_id, what, repo, at, session, host, reason) VALUES (?, ?, ?, ?, ?, ?, ?)",
			pid,
			what,
			repo,
			input.by.at,
			input.by.session,
			input.by.host,
			input.by.reason,
		);
	};

	sql.tx(() => {
		// 0. Absorb empty target stub project (if --merge-empty) before taking its name.
		if (absorbTargetPid !== undefined) {
			sql.exec("UPDATE sessions SET project_id = ? WHERE project_id = ?", pid, absorbTargetPid);
			sql.exec("UPDATE history SET project_id = ? WHERE project_id = ?", pid, absorbTargetPid);
			sql.exec("DELETE FROM project_repos WHERE project_id = ?", absorbTargetPid);
			sql.exec("DELETE FROM project_aliases WHERE project_id = ?", absorbTargetPid);
			sql.exec("DELETE FROM project_repo_aliases WHERE project_id = ?", absorbTargetPid);
			sql.exec("DELETE FROM project_changes WHERE project_id = ?", absorbTargetPid);
			sql.exec("DELETE FROM projects WHERE id = ?", absorbTargetPid);
			recordChange("merged-empty", newName);
		}
		if (absorbStubRepoId) {
			sql.exec("DELETE FROM repos WHERE id = ?", absorbStubRepoId);
		}

		// 1. Update projects & project_aliases.
		if (projectRenamed) {
			sql.exec("UPDATE projects SET name = ? WHERE id = ?", newName, pid);
			sql.exec("DELETE FROM project_aliases WHERE alias = ? AND project_id = ?", newName, pid);
			if (!noAlias) {
				sql.exec(
					`INSERT INTO project_aliases (alias, project_id, created_at)
					 VALUES (?, ?, ?)
					 ON CONFLICT (alias) DO UPDATE SET project_id = excluded.project_id, created_at = excluded.created_at`,
					oldName,
					pid,
					nowMs,
				);
			}
			recordChange("renamed", `${oldName} -> ${newName}`);
		}

		// 2. Update repos, project_repos, and project_repo_aliases.
		if (oldRepo && (repoIdRenamed || repoUrlChanged)) {
			const updatedRepo = clone(RepoSchema, oldRepo);
			updatedRepo.id = newRepoId;
			updatedRepo.url = newRepoUrl;
			updatedRepo.reminder = undefined;
			updatedRepo.aliasIds = addUniqueSorted(
				updatedRepo.aliasIds,
				!noAlias && repoIdRenamed ? oldRepoId : "",
				newRepoId,
			);
			updatedRepo.aliasUrls = addUniqueSorted(
				updatedRepo.aliasUrls,
				!noAlias && remoteChanged ? oldRemote : "",
				newRemote,
			);
			if (repoIdRenamed) {
				sql.exec("DELETE FROM repos WHERE id = ?", oldRepoId);
			}
			sql.exec(
				"INSERT INTO repos (id, doc) VALUES (?, ?) ON CONFLICT (id) DO UPDATE SET doc = excluded.doc",
				newRepoId,
				marshal(RepoSchema, updatedRepo),
			);
			if (remoteChanged) {
				sql.exec("DELETE FROM project_repos WHERE project_id = ? AND remote = ?", pid, oldRemote);
				sql.exec(
					"INSERT INTO project_repos (project_id, remote) VALUES (?, ?) ON CONFLICT DO NOTHING",
					pid,
					newRemote,
				);
				sql.exec(
					"DELETE FROM project_repo_aliases WHERE remote = ? AND project_id = ?",
					newRemote,
					pid,
				);
				if (!noAlias && oldRemote) {
					sql.exec(
						`INSERT INTO project_repo_aliases (remote, project_id, created_at)
						 VALUES (?, ?, ?)
						 ON CONFLICT (remote) DO UPDATE SET project_id = excluded.project_id, created_at = excluded.created_at`,
						oldRemote,
						pid,
						nowMs,
					);
				}
			}
			recordChange(
				"repo_renamed",
				`${oldRepoId} (${oldRemote || oldRepo.url}) -> ${newRepoId} (${newRemote || newRepoUrl})`,
			);
		}

		// 3. Update project_id-keyed tables that also store project/repo strings in columns or JSON docs.
		for (const r of sql.exec(
			"SELECT id, scope_key, repo, doc FROM memories WHERE project_id = ?",
			pid,
		)) {
			const m = unmarshal(MemorySchema, str(r.doc));
			let dirty = false;
			let scopeKey = str(r.scope_key);
			let repoCol = str(r.repo);
			if (projectRenamed && scopeKey === oldName) {
				scopeKey = newName;
				m.project = newName;
				dirty = true;
			}
			if (repoIdRenamed && (repoCol === oldRepoId || m.repo === oldRepoId)) {
				repoCol = newRepoId;
				m.repo = newRepoId;
				dirty = true;
			}
			if (dirty) {
				sql.exec(
					"UPDATE memories SET scope_key = ?, repo = ?, doc = ? WHERE id = ?",
					scopeKey,
					repoCol,
					marshal(MemorySchema, m),
					num(r.id),
				);
			}
		}

		for (const r of sql.exec(
			"SELECT id, scope_key, repo, doc FROM skills WHERE project_id = ?",
			pid,
		)) {
			const s = unmarshal(SkillSchema, str(r.doc));
			let dirty = false;
			let scopeKey = str(r.scope_key);
			let repoCol = str(r.repo);
			if (projectRenamed && scopeKey === oldName) {
				scopeKey = newName;
				s.project = newName;
				s.uri = skillUri(s.scope, newName, s.name);
				dirty = true;
			}
			if (repoIdRenamed && (repoCol === oldRepoId || s.repo === oldRepoId)) {
				repoCol = newRepoId;
				s.repo = newRepoId;
				dirty = true;
			}
			if (dirty) {
				sql.exec(
					"UPDATE skills SET scope_key = ?, repo = ?, doc = ? WHERE id = ?",
					scopeKey,
					repoCol,
					marshal(SkillSchema, s),
					num(r.id),
				);
			}
		}

		for (const r of sql.exec("SELECT id, repo_id, doc FROM history WHERE project_id = ?", pid)) {
			const h = unmarshal(FinishedCommandSchema, str(r.doc));
			let dirty = false;
			let repoCol = str(r.repo_id);
			if (projectRenamed && h.project === oldName) {
				h.project = newName;
				dirty = true;
			}
			if (repoIdRenamed && repoCol === oldRepoId) {
				repoCol = newRepoId;
				dirty = true;
			}
			if (dirty) {
				sql.exec(
					"UPDATE history SET repo_id = ?, doc = ? WHERE id = ?",
					repoCol,
					marshal(FinishedCommandSchema, h),
					str(r.id),
				);
			}
		}

		for (const r of sql.exec("SELECT id, repo, doc FROM questions WHERE project_id = ?", pid)) {
			const q = unmarshal(QuestionSchema, str(r.doc));
			let dirty = false;
			let repoCol = str(r.repo);
			if (projectRenamed && q.project === oldName) {
				q.project = newName;
				dirty = true;
			}
			if (repoIdRenamed && (repoCol === oldRepoId || q.repo === oldRepoId)) {
				repoCol = newRepoId;
				q.repo = newRepoId;
				dirty = true;
			}
			if (dirty) {
				sql.exec(
					"UPDATE questions SET repo = ?, doc = ? WHERE id = ?",
					repoCol,
					marshal(QuestionSchema, q),
					num(r.id),
				);
			}
		}

		for (const r of sql.exec("SELECT name, doc FROM schedules WHERE project_id = ?", pid)) {
			const sc = unmarshal(ScheduledCommandSchema, str(r.doc));
			let dirty = false;
			if (projectRenamed && sc.project === oldName) {
				sc.project = newName;
				dirty = true;
			}
			if (repoIdRenamed && sc.repo === oldRepoId) {
				sc.repo = newRepoId;
				dirty = true;
			}
			if (repoIdRenamed && sc.command?.repo === oldRepoId) {
				sc.command.repo = newRepoId;
				dirty = true;
			}
			if (dirty) {
				sql.exec(
					"UPDATE schedules SET doc = ? WHERE name = ?",
					marshal(ScheduledCommandSchema, sc),
					str(r.name),
				);
			}
		}

		for (const r of sql.exec("SELECT id, doc FROM reviews WHERE project_id = ?", pid)) {
			const rv = unmarshal(ReviewSchema, str(r.doc));
			let dirty = false;
			if (projectRenamed && rv.project === oldName) {
				rv.project = newName;
				dirty = true;
			}
			if (repoIdRenamed && rv.repo === oldRepoId) {
				rv.repo = newRepoId;
				dirty = true;
			}
			if (dirty) {
				sql.exec("UPDATE reviews SET doc = ? WHERE id = ?", marshal(ReviewSchema, rv), num(r.id));
			}
		}

		for (const r of sql.exec(
			"SELECT id, git_repo, summary_doc, doc FROM benchmarks WHERE project_id = ?",
			pid,
		)) {
			const summary = unmarshal(BenchmarkSummarySchema, str(r.summary_doc));
			const full = unmarshal(BenchmarkRunSchema, str(r.doc));
			let dirty = false;
			let gitRepo = str(r.git_repo);
			if (projectRenamed) {
				if (summary.project === oldName) {
					summary.project = newName;
					dirty = true;
				}
				if (full.project === oldName) {
					full.project = newName;
					dirty = true;
				}
			}
			if (repoIdRenamed && gitRepo === oldRepoId) {
				gitRepo = newRepoId;
				if (summary.git) summary.git.repo = newRepoId;
				if (full.git) full.git.repo = newRepoId;
				dirty = true;
			}
			if (dirty) {
				sql.exec(
					"UPDATE benchmarks SET git_repo = ?, summary_doc = ?, doc = ? WHERE id = ?",
					gitRepo,
					marshal(BenchmarkSummarySchema, summary),
					marshal(BenchmarkRunSchema, full),
					num(r.id),
				);
			}
		}

		if (projectRenamed) {
			for (const r of sql.exec("SELECT id, doc FROM persistent_agents WHERE project_id = ?", pid)) {
				const ag = unmarshal(PersistentAgentSchema, str(r.doc));
				if (ag.project === oldName) {
					ag.project = newName;
					sql.exec(
						"UPDATE persistent_agents SET doc = ? WHERE id = ?",
						marshal(PersistentAgentSchema, ag),
						num(r.id),
					);
				}
			}
		}

		if (projectRenamed) {
			for (const r of sql.exec("SELECT id, doc FROM board_messages WHERE project_id = ?", pid)) {
				const msg = unmarshal(BoardMessageSchema, str(r.doc));
				if (msg.project === oldName) {
					msg.project = newName;
					sql.exec(
						"UPDATE board_messages SET doc = ? WHERE id = ?",
						marshal(BoardMessageSchema, msg),
						num(r.id),
					);
				}
			}
			for (const r of sql.exec("SELECT seq, doc FROM board_events WHERE project_id = ?", pid)) {
				const ev = unmarshal(BoardEventSchema, str(r.doc));
				let dirty = false;
				if (ev.project === oldName) {
					ev.project = newName;
					dirty = true;
				}
				if (ev.message && ev.message.project === oldName) {
					ev.message.project = newName;
					dirty = true;
				}
				if (dirty) {
					sql.exec(
						"UPDATE board_events SET doc = ? WHERE seq = ?",
						marshal(BoardEventSchema, ev),
						num(r.seq),
					);
				}
			}
		}

		// 4. Update project-name-keyed tables (warm shared_bases, snapshots, captures, freshens, CI, failure watches, node_state bases).
		for (const r of sql.exec(
			"SELECT tenant, cell, base FROM shared_bases WHERE project = ?",
			oldName,
		)) {
			const sb = unmarshal(SharedBaseSchema, str(r.base));
			if (projectRenamed && sb.cell) {
				sb.cell.project = newName;
			}
			if (repoIdRenamed) {
				remapRecordKey(sb.repos, oldRepoId, newRepoId);
			}
			sql.exec(
				"UPDATE shared_bases SET project = ?, base = ? WHERE tenant = ? AND cell = ?",
				newName,
				marshal(SharedBaseSchema, sb),
				str(r.tenant),
				str(r.cell),
			);
		}

		for (const r of sql.exec(
			"SELECT id, doc FROM workspace_snapshots WHERE project = ?",
			oldName,
		)) {
			const snap = unmarshal(WorkspaceSnapshotSchema, str(r.doc));
			if (projectRenamed) snap.project = newName;
			if (repoIdRenamed && snap.meta) {
				remapRecordKey(snap.meta.repos, oldRepoId, newRepoId);
				snap.meta.repoTrees = {};
			}
			sql.exec(
				"UPDATE workspace_snapshots SET project = ?, doc = ? WHERE id = ?",
				newName,
				marshal(WorkspaceSnapshotSchema, snap),
				str(r.id),
			);
		}

		for (const r of sql.exec("SELECT id, doc FROM workspace_captures WHERE project = ?", oldName)) {
			const cap = unmarshal(WorkspaceCaptureSchema, str(r.doc));
			if (projectRenamed) cap.project = newName;
			if (repoIdRenamed && cap.meta) {
				remapRecordKey(cap.meta.repos, oldRepoId, newRepoId);
				cap.meta.repoTrees = {};
			}
			sql.exec(
				"UPDATE workspace_captures SET project = ?, doc = ? WHERE id = ?",
				newName,
				marshal(WorkspaceCaptureSchema, cap),
				str(r.id),
			);
		}

		for (const r of sql.exec("SELECT id, doc FROM base_freshens WHERE project = ?", oldName)) {
			const bf = unmarshal(BaseFreshenSchema, str(r.doc));
			if (projectRenamed) bf.project = newName;
			if (repoIdRenamed) {
				for (const cr of bf.repos) {
					if (cr.repo === oldRepoId) cr.repo = newRepoId;
				}
			}
			sql.exec(
				"UPDATE base_freshens SET project = ?, doc = ? WHERE id = ?",
				newName,
				marshal(BaseFreshenSchema, bf),
				str(r.id),
			);
		}

		if (projectRenamed) {
			sql.exec("UPDATE ci_runs SET project = ? WHERE project = ?", newName, oldName);
			sql.exec("UPDATE ci_attempts SET project = ? WHERE project = ?", newName, oldName);
			sql.exec("UPDATE ci_workflows SET project = ? WHERE project = ?", newName, oldName);
			sql.exec("UPDATE ci_github_webhooks SET project = ? WHERE project = ?", newName, oldName);
			sql.exec("UPDATE ci_job_skips SET project = ? WHERE project = ?", newName, oldName);
		}
		if (repoIdRenamed) {
			sql.exec(
				"UPDATE ci_runs SET repo = ? WHERE project = ? AND repo = ?",
				newRepoId,
				newName,
				oldRepoId,
			);
			sql.exec(
				"UPDATE ci_attempts SET repo = ? WHERE project = ? AND repo = ?",
				newRepoId,
				newName,
				oldRepoId,
			);
			sql.exec(
				"UPDATE ci_workflows SET repo = ? WHERE project = ? AND repo = ?",
				newRepoId,
				newName,
				oldRepoId,
			);
			sql.exec(
				"UPDATE ci_github_webhooks SET repo = ? WHERE project = ? AND repo = ?",
				newRepoId,
				newName,
				oldRepoId,
			);
			sql.exec(
				"UPDATE ci_job_skips SET repo = ? WHERE project = ? AND repo = ?",
				newRepoId,
				newName,
				oldRepoId,
			);
		}
		if (githubRepoChanged) {
			sql.exec(
				"UPDATE ci_runs SET github_repo = ? WHERE project = ? AND github_repo = ?",
				newGithubRepo,
				newName,
				oldGithubRepo,
			);
			sql.exec(
				"UPDATE ci_github_webhooks SET github_repo = ? WHERE project = ? AND github_repo = ?",
				newGithubRepo,
				newName,
				oldGithubRepo,
			);
		}

		for (const r of sql.exec("SELECT name, doc FROM failure_watches WHERE project = ?", oldName)) {
			const fw = unmarshal(FailureWatchSchema, str(r.doc));
			if (projectRenamed) fw.project = newName;
			sql.exec(
				"UPDATE failure_watches SET project = ?, doc = ? WHERE name = ?",
				newName,
				marshal(FailureWatchSchema, fw),
				str(r.name),
			);
		}

		// Update cached node_state base views so `project bases NEW_NAME` reflects
		// workers' warm bases immediately even before their next heartbeat.
		for (const r of sql.exec("SELECT node_id, id, doc FROM node_state WHERE kind = 'base'")) {
			const b = unmarshal(BaseSchema, str(r.doc));
			if (b.project !== oldName) continue;
			if (projectRenamed) {
				b.project = newName;
				if (b.cladefsCell) b.cladefsCell.project = newName;
			}
			if (repoIdRenamed) {
				for (const cr of b.repos) {
					if (cr.repo === oldRepoId) cr.repo = newRepoId;
				}
			}
			sql.exec(
				"UPDATE node_state SET doc = ? WHERE node_id = ? AND kind = 'base' AND id = ?",
				marshal(BaseSchema, b),
				str(r.node_id),
				str(r.id),
			);
		}
	});

	sql.invalidateAllCaches();
	return projects.get(newName);
}
