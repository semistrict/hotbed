import {
	ProjectChangeSchema,
	ProjectSchema,
	RepoSchema,
	StampSchema,
	type Project,
	type ProjectChange,
	type Repo,
	type RepoFileFingerprint,
	type Stamp,
	type Step,
} from "../gen/hotbed/v1/hotbed_pb.ts";
import { big, num, str } from "../sql-values.ts";
import { ErrorCode, hotbedError } from "../errors.ts";
import { canonicalRemote } from "../gitops.ts";
import { fingerprintsEqual, normalizeRepoFingerprint } from "../memory-filter.ts";
import { create, clone } from "@bufbuild/protobuf";
import { marshal, unmarshal, type Row, type SqlKernel } from "./kernel.ts";

/** Projects (their repos, setup and change log) and the cluster's registered repos. */
export class ProjectStore {
	/**
	 * In-memory caches for projects, project_repos, and repos. ProjectStore is
	 * the sole writer of these tables in ControllerDO; caching avoids ~100 SQLite
	 * row reads and protobuf JSON unmarshals on every 5s heartbeat and 1s cockpit
	 * snapshot.
	 */
	private reposCache: Repo[] | null = null;
	private projectsCache: Project[] | null = null;
	private projectsByNameCache: Map<string, Project> | null = null;
	private projectIdsByNameCache: Map<string, number> | null = null;
	private projectsByRemoteCache: Map<string, Project[]> | null = null;
	private onRepoFingerprintChanged?: () => void;

	constructor(private readonly sql: SqlKernel) {
		this.sql.onRollback(() => {
			this.invalidateRepos();
			this.invalidateProjects();
		});
	}

	setOnRepoFingerprintChanged(fn: () => void): void {
		this.onRepoFingerprintChanged = fn;
	}

	private loadRepos(): Repo[] {
		if (this.reposCache === null) {
			this.reposCache = this.sql
				.exec("SELECT doc FROM repos ORDER BY id")
				.toArray()
				.map((r) => unmarshal(RepoSchema, str(r.doc)));
		}
		return this.reposCache;
	}

	private invalidateRepos(): void {
		this.reposCache = null;
	}

	private invalidateProjects(): void {
		this.projectsCache = null;
		this.projectsByNameCache = null;
		this.projectIdsByNameCache = null;
		this.projectsByRemoteCache = null;
	}

	private loadProjects(): {
		list: Project[];
		byName: Map<string, Project>;
		idsByName: Map<string, number>;
		byRemote: Map<string, Project[]>;
	} {
		if (
			this.projectsCache !== null &&
			this.projectsByNameCache !== null &&
			this.projectIdsByNameCache !== null &&
			this.projectsByRemoteCache !== null
		) {
			return {
				list: this.projectsCache,
				byName: this.projectsByNameCache,
				idsByName: this.projectIdsByNameCache,
				byRemote: this.projectsByRemoteCache,
			};
		}
		const rows = this.sql
			.exec("SELECT id, name, created_at, setup FROM projects ORDER BY name")
			.toArray();
		const repoRows = this.sql
			.exec("SELECT project_id, remote FROM project_repos ORDER BY project_id, remote")
			.toArray();
		const aliasRows = this.sql
			.exec("SELECT project_id, alias FROM project_aliases ORDER BY project_id, alias")
			.toArray();
		const repoAliasRows = this.sql
			.exec("SELECT project_id, remote FROM project_repo_aliases ORDER BY project_id, remote")
			.toArray();
		const byPid = new Map<number, string[]>();
		for (const r of repoRows) {
			const pid = num(r.project_id);
			let list = byPid.get(pid);
			if (!list) {
				list = [];
				byPid.set(pid, list);
			}
			list.push(str(r.remote));
		}
		const aliasesByPid = new Map<number, string[]>();
		for (const r of aliasRows) {
			const pid = num(r.project_id);
			let list = aliasesByPid.get(pid);
			if (!list) {
				list = [];
				aliasesByPid.set(pid, list);
			}
			list.push(str(r.alias));
		}
		const repoAliasesByPid = new Map<number, string[]>();
		for (const r of repoAliasRows) {
			const pid = num(r.project_id);
			let list = repoAliasesByPid.get(pid);
			if (!list) {
				list = [];
				repoAliasesByPid.set(pid, list);
			}
			list.push(str(r.remote));
		}
		const list: Project[] = [];
		const byName = new Map<string, Project>();
		const idsByName = new Map<string, number>();
		const byRemote = new Map<string, Project[]>();
		for (const r of rows) {
			const pid = num(r.id);
			const remotes = byPid.get(pid) ?? [];
			const aliases = aliasesByPid.get(pid) ?? [];
			const repoAliases = repoAliasesByPid.get(pid) ?? [];
			const p = this.fromRow(r, remotes, aliases, repoAliases);
			list.push(p);
			byName.set(p.name, p);
			idsByName.set(p.name, pid);
			for (const remote of remotes) {
				let holders = byRemote.get(remote);
				if (!holders) {
					holders = [];
					byRemote.set(remote, holders);
				}
				holders.push(p);
			}
		}
		// Register project name aliases and remote aliases after primary names so
		// an exact project name always wins if ever shadowed.
		for (const r of rows) {
			const pid = num(r.id);
			const p = byName.get(str(r.name));
			if (!p) continue;
			for (const alias of p.aliases) {
				if (!byName.has(alias)) {
					byName.set(alias, p);
					idsByName.set(alias, pid);
				}
			}
			for (const remote of p.repoAliases) {
				let holders = byRemote.get(remote);
				if (!holders) {
					holders = [];
					byRemote.set(remote, holders);
				}
				if (!holders.includes(p)) {
					holders.push(p);
				}
			}
		}
		this.projectsCache = list;
		this.projectsByNameCache = byName;
		this.projectIdsByNameCache = idsByName;
		this.projectsByRemoteCache = byRemote;
		return { list, byName, idsByName, byRemote };
	}

	putRepo(repo: Repo): void {
		const copy = clone(RepoSchema, repo);
		copy.reminder = undefined;
		if (!copy.fileFingerprint) {
			const existing = this.loadRepos().find((r) => r.id === repo.id);
			if (existing?.fileFingerprint) {
				copy.fileFingerprint = existing.fileFingerprint;
			}
		}
		try {
			this.sql.exec(
				"INSERT INTO repos (id, doc) VALUES (?, ?) ON CONFLICT (id) DO UPDATE SET doc = excluded.doc",
				repo.id,
				marshal(RepoSchema, copy),
			);
		} finally {
			this.invalidateRepos();
		}
	}

	deleteRepo(id: string): boolean {
		try {
			const cur = this.sql.exec("DELETE FROM repos WHERE id = ?", id);
			return cur.rowsWritten > 0;
		} finally {
			this.invalidateRepos();
		}
	}

	listRepos(): Repo[] {
		return this.loadRepos().map((r) => clone(RepoSchema, r));
	}

	/** Look up a project by canonical name or alias without throwing. */
	find(name: string): Project | undefined {
		const p = this.loadProjects().byName.get(name);
		return p ? clone(ProjectSchema, p) : undefined;
	}

	/**
	 * Cached file fingerprints of all repos belonging to `projectName`.
	 * Reads purely from in-memory caches (0 SQLite reads when warm).
	 */
	fingerprintsForProject(projectName: string): RepoFileFingerprint[] {
		if (!projectName) return [];
		const proj = this.loadProjects().byName.get(projectName);
		if (!proj || proj.repos.length === 0) return [];
		const remotes = new Set(proj.repos);
		const out: RepoFileFingerprint[] = [];
		for (const r of this.loadRepos()) {
			if (!r.fileFingerprint) continue;
			const remote = canonicalRemote(r.url);
			if (remote && remotes.has(remote)) {
				out.push(r.fileFingerprint);
			}
		}
		return out;
	}

	/**
	 * Updates a repo's cached file fingerprint if its Git tree or contents changed.
	 * Returns true iff the fingerprint was updated (0 SQLite writes when unchanged).
	 */
	updateRepoFingerprint(
		target: { repoId?: string; remote?: string },
		rawFp: RepoFileFingerprint | undefined,
	): boolean {
		const fp = normalizeRepoFingerprint(rawFp);
		if (!fp) return false;
		const wantId = target.repoId?.trim() ?? "";
		const wantRemote = target.remote ? canonicalRemote(target.remote) : "";
		if (!wantId && !wantRemote) return false;
		const repos = this.loadRepos();
		const match = repos.find(
			(r) =>
				(wantId !== "" && r.id === wantId) ||
				(wantRemote !== "" && canonicalRemote(r.url) === wantRemote),
		);
		if (!match) return false;
		if (fingerprintsEqual(match.fileFingerprint, fp)) return false;
		const copy = clone(RepoSchema, match);
		copy.reminder = undefined;
		copy.fileFingerprint = fp;
		try {
			this.sql.exec(
				"INSERT INTO repos (id, doc) VALUES (?, ?) ON CONFLICT (id) DO UPDATE SET doc = excluded.doc",
				copy.id,
				marshal(RepoSchema, copy),
			);
		} finally {
			this.invalidateRepos();
		}
		this.onRepoFingerprintChanged?.();
		return true;
	}

	// ---- projects -------------------------------------------------------

	private recordChange(pid: number, what: string, repo: string, by: Stamp): void {
		this.sql.exec(
			"INSERT INTO project_changes (project_id, what, repo, at, session, host, reason) VALUES (?, ?, ?, ?, ?, ?, ?)",
			pid,
			what,
			repo,
			by.at,
			by.session,
			by.host,
			by.reason,
		);
	}

	tryIdByName(name: string): number | undefined {
		return this.loadProjects().idsByName.get(name);
	}

	idByName(name: string): number {
		const pid = this.tryIdByName(name);
		if (pid === undefined) {
			throw hotbedError(ErrorCode.NotFound, `no project ${name}`).withSuggestion(
				"hotbed project ls",
			);
		}
		return pid;
	}

	add(name: string, remotes: string[], by: Stamp): Project {
		try {
			return this.sql.tx(() => {
				const canonical = this.loadProjects().byName.get(name)?.name ?? name;
				const ins = this.sql.exec(
					"INSERT INTO projects (name, created_at) VALUES (?, ?) ON CONFLICT (name) DO NOTHING",
					canonical,
					by.at,
				);
				if (ins.rowsWritten > 0) {
					this.invalidateProjects();
				}
				const pid = this.idByName(canonical);
				if (ins.rowsWritten > 0) {
					this.recordChange(pid, "created", "", by);
				}
				for (const remote of remotes) {
					const added = this.sql.exec(
						"INSERT INTO project_repos (project_id, remote) VALUES (?, ?) ON CONFLICT DO NOTHING",
						pid,
						remote,
					);
					if (added.rowsWritten > 0) {
						this.recordChange(pid, "added", remote, by);
					}
				}
				this.invalidateProjects();
				return this.get(canonical);
			});
		} catch (err) {
			this.invalidateProjects();
			throw err;
		}
	}

	removeRepos(name: string, remotes: string[], by: Stamp): Project {
		try {
			return this.sql.tx(() => {
				const pid = this.idByName(name);
				for (const remote of remotes) {
					const del = this.sql.exec(
						"DELETE FROM project_repos WHERE project_id = ? AND remote = ?",
						pid,
						remote,
					);
					if (del.rowsWritten === 0) {
						throw hotbedError(
							ErrorCode.NotFound,
							`project ${name} does not hold ${remote}`,
						).withSuggestion(`hotbed project show ${name}`);
					}
					this.recordChange(pid, "removed", remote, by);
				}
				this.invalidateProjects();
				return this.get(name);
			});
		} catch (err) {
			this.invalidateProjects();
			throw err;
		}
	}

	/** Changes name's setup as edit does, as its next revision, kept beside every earlier one. */
	editSetup(name: string, at: number, edit: (p: Project) => void): Project {
		try {
			return this.sql.tx(() => {
				const p = this.get(name);
				edit(p);
				p.setupRevision += 1n;
				const setupOnly = marshal(
					ProjectSchema,
					create(ProjectSchema, {
						steps: p.steps,
						hosts: p.hosts,
						scratchEpoch: p.scratchEpoch,
						setupRevision: p.setupRevision,
					}),
				);
				const pid = this.idByName(name);
				this.sql.exec("UPDATE projects SET setup = ? WHERE id = ?", setupOnly, pid);
				this.sql.exec(
					"INSERT INTO project_setups (project_id, revision, setup, at) VALUES (?, ?, ?, ?)",
					pid,
					p.setupRevision,
					setupOnly,
					at,
				);
				this.invalidateProjects();
				return p;
			});
		} catch (err) {
			this.invalidateProjects();
			throw err;
		}
	}

	/**
	 * The steps of p's current setup that its revision `since` did not have
	 * (by name and script hash): what a workspace set up at that revision
	 * lacks. Revision 0, the setup every project starts with, has no steps.
	 * Undefined when that revision was never kept (before revisions were),
	 * so what it had is unknown.
	 */
	stepsSince(p: Project, since: bigint): Step[] | undefined {
		if (since === 0n) return p.steps;
		if (since === p.setupRevision) return [];
		const rows = this.sql
			.exec(
				"SELECT setup FROM project_setups WHERE project_id = ? AND revision = ?",
				this.idByName(p.name),
				since,
			)
			.toArray();
		if (rows.length === 0) return undefined;
		const had = new Set(
			unmarshal(ProjectSchema, str(rows[0].setup)).steps.map((s) => `${s.name}\0${s.hash}`),
		);
		return p.steps.filter((s) => !had.has(`${s.name}\0${s.hash}`));
	}

	has(name: string): boolean {
		return this.loadProjects().byName.has(name);
	}

	get(name: string): Project {
		const found = this.loadProjects().byName.get(name);
		if (!found) {
			throw hotbedError(ErrorCode.NotFound, `no project ${name}`).withSuggestion(
				"hotbed project ls",
			);
		}
		return clone(ProjectSchema, found);
	}

	list(): Project[] {
		return this.loadProjects().list.map((p) => clone(ProjectSchema, p));
	}

	holding(remote: string): Project[] {
		const holders = this.loadProjects().byRemote.get(remote);
		return holders ? holders.map((p) => clone(ProjectSchema, p)) : [];
	}

	history(name: string): ProjectChange[] {
		const pid = this.idByName(name);
		return this.sql
			.exec(
				"SELECT seq, what, repo, at, session, host, reason FROM project_changes WHERE project_id = ? ORDER BY seq",
				pid,
			)
			.toArray()
			.map((r) =>
				create(ProjectChangeSchema, {
					seq: big(r.seq),
					what: str(r.what),
					repo: str(r.repo),
					by: create(StampSchema, {
						at: big(r.at),
						session: str(r.session),
						host: str(r.host),
						reason: str(r.reason),
					}),
				}),
			);
	}

	private fromRow(r: Row, remotes: string[], aliases: string[], repoAliases: string[]): Project {
		const setup = unmarshal(ProjectSchema, str(r.setup) || "{}");
		return create(ProjectSchema, {
			name: str(r.name),
			repos: remotes,
			aliases,
			repoAliases,
			createdAt: big(r.created_at),
			steps: setup.steps,
			hosts: setup.hosts,
			scratchEpoch: setup.scratchEpoch,
			setupRevision: setup.setupRevision,
		});
	}
}
