import { clone } from "@bufbuild/protobuf";
import {
	BaseFreshenSchema,
	BaseSchema,
	BenchmarkRunSchema,
	BenchmarkSummarySchema,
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
	by: Stamp;
	allowLocalRepos: boolean;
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
	const wantRepoRename = Boolean(
		input.repoId?.trim() || input.newRepoId?.trim() || input.newRepoUrl?.trim(),
	);

	const targetPid = projects.tryIdByName(newName);
	if (targetPid !== undefined && targetPid !== pid) {
		const holder = projects.get(newName);
		const detail =
			holder.name === newName
				? `project ${newName} already exists`
				: `${newName} is already an alias for project ${holder.name}`;
		throw hotbedError(ErrorCode.Conflict, detail).withSuggestion("hotbed project ls");
	}

	let oldRepo: Repo | undefined;
	let newRepoId = "";
	let newRepoUrl = "";
	let oldRemote = "";
	let newRemote = "";
	if (wantRepoRename) {
		const allRepos = projects.listRepos();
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
		const collideRepo = allRepos.find((r) => r.id === newRepoId && r.id !== oldRepo!.id);
		if (collideRepo) {
			throw hotbedError(
				ErrorCode.Conflict,
				`repo ${newRepoId} already exists (${collideRepo.url})`,
			).withSuggestion("pass --new-repo with a free repo name, or check `hotbed repo ls`");
		}
		newRepoUrl = input.newRepoUrl?.trim() || oldRepo.url;
		validateRepoURL(newRepoUrl, input.allowLocalRepos);
		oldRemote = canonicalRemote(oldRepo.url);
		newRemote = canonicalRemote(newRepoUrl);
		if (newRemote && newRemote !== oldRemote) {
			const otherHolders = projects
				.holding(newRemote)
				.filter((p) => p.name !== oldName)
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
