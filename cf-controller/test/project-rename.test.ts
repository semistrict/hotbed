import { env, runInDurableObject } from "cloudflare:test";
import { describe, expect, it } from "vitest";
import { INTERNAL_AUTH_HEADER, INTERNAL_ORG_HEADER, type CallerIdentity } from "../src/auth.ts";
import type { ControllerDO, ControllerEnv } from "../src/controller-do.ts";
import type { ControllerStore } from "../src/store/index.ts";

function adminCaller(login = "tester@hotbed.test"): CallerIdentity {
	return {
		role: "owner",
		nodeId: `user:${login}`,
		hostname: login,
		login,
		userId: `user_${login}`,
		orgId: "org_rename_test",
		orgRole: "admin",
		authMethod: "bouncer-token",
	};
}

async function rpc<T = Record<string, unknown>>(
	doName: string,
	proc: string,
	body: Record<string, unknown>,
	caller: CallerIdentity = adminCaller(),
): Promise<{ status: number; data: T }> {
	const testEnv = env as unknown as ControllerEnv;
	const stub = testEnv.CONTROLLER.getByName(doName);
	const res = await stub.handleHttpRequest(
		new Request(`https://controller.test${proc}`, {
			method: "POST",
			headers: {
				"Content-Type": "application/json",
				[INTERNAL_AUTH_HEADER]: JSON.stringify(caller),
				[INTERNAL_ORG_HEADER]: caller.orgId,
			},
			body: JSON.stringify(body),
		}),
	);
	const data = (await res.json()) as T;
	return { status: res.status, data };
}

describe("ClusterService.RenameProject", () => {
	it("renames project and repo, carries over board/memories/sessions/warm bases, and keeps aliases", async () => {
		const doName = `project-rename-${crypto.randomUUID()}`;
		const admin = adminCaller();

		// 1. Register repo & auto-create project `falsum`.
		expect(
			(
				await rpc(
					doName,
					"/hotbed.v1.ClusterService/PutRepo",
					{
						repo: {
							id: "falsum",
							url: "https://github.com/semistrict/falsum.git",
						},
					},
					admin,
				)
			).status,
		).toBe(200);

		// 2. Start a session in `falsum` via its old remote.
		const sess = await rpc<{ id: string; project: string }>(
			doName,
			"/hotbed.v1.SessionService/StartSession",
			{
				id: "crisp-turtle",
				agent: "codex",
				remote: "git@github.com:semistrict/falsum.git",
			},
			admin,
		);
		expect(sess.status).toBe(200);
		expect(sess.data.project).toBe("falsum");

		// 3. Post a board task and a project memory under `falsum`.
		const posted = await rpc<{ task?: { id: string } }>(
			doName,
			"/hotbed.v1.BoardService/CreateBoardTask",
			{
				project: "falsum",
				sessionId: "crisp-turtle",
				text: "# Carry over board task",
			},
			admin,
		);
		expect(posted.status).toBe(200);
		expect(Number(posted.data.task?.id ?? 0)).toBeGreaterThan(0);

		expect(
			(
				await rpc(
					doName,
					"/hotbed.v1.MemoryService/ProposeMemory",
					{
						project: "falsum",
						sessionId: "crisp-turtle",
						rationale: "test memory carryover across project rename",
						content: {
							slug: "falsum-note",
							summary: "Applies to falsum/falsim builds",
							body: "Keep this memory across rename",
						},
					},
					admin,
				)
			).status,
		).toBe(200);

		// 4. Join a worker and report a warm SharedBase for `falsum`.
		const workerCaller: CallerIdentity = {
			...admin,
			nodeId: "node-ubu1",
			hostname: "ubu1",
		};
		const joined = await rpc<{ clusterId: string }>(
			doName,
			"/hotbed.v1.ClusterService/Join",
			{},
			workerCaller,
		);
		expect(joined.status).toBe(200);
		const clusterId = joined.data.clusterId;

		const testEnv = env as unknown as ControllerEnv;
		const stub = testEnv.CONTROLLER.getByName(doName);
		let tenantId = 0n;
		await runInDurableObject(stub, (instance: ControllerDO) => {
			const ctrl = (instance as unknown as { ctrl: { cladefsTenantId: bigint | null } }).ctrl;
			tenantId = ctrl.cladefsTenantId ?? 0n;
		});

		expect(
			(
				await rpc(
					doName,
					"/hotbed.v1.ClusterService/Heartbeat",
					{
						clusterId,
						resources: {
							os: "linux",
							arch: "amd64",
							cpus: 16,
							memoryBytes: String(16 * 1024 * 1024 * 1024),
							runtimes: ["vm"],
							version: "dev (test)",
						},
						heldBases: [
							{
								cell: {
									tenant: tenantId.toString(),
									cell: "123456789",
									version: "987654321",
									baseId: "falsum-vm-abc",
									project: "falsum",
									arch: "amd64",
									runtime: "vm",
								},
								repos: { falsum: "deadbeef" },
							},
						],
					},
					workerCaller,
				)
			).status,
		).toBe(200);

		// 5. Rename `falsum` -> `falsim` with new GitHub URL.
		const renamed = await rpc<{
			name: string;
			repos: string[];
			aliases?: string[];
			repoAliases?: string[];
			boardThreads?: number;
			openBoardTasks?: number;
			liveSessions?: number;
		}>(
			doName,
			"/hotbed.v1.ClusterService/RenameProject",
			{
				name: "falsum",
				newName: "falsim",
				repoUrl: "https://github.com/semistrict/falsim.git",
			},
			admin,
		);
		expect(renamed.status).toBe(200);
		expect(renamed.data.name).toBe("falsim");
		expect(renamed.data.repos).toEqual(["github.com/semistrict/falsim"]);
		expect(renamed.data.aliases).toEqual(["falsum"]);
		expect(renamed.data.repoAliases).toEqual(["github.com/semistrict/falsum"]);
		expect(renamed.data.boardThreads).toBe(1);
		expect(renamed.data.openBoardTasks).toBe(1);
		expect(renamed.data.liveSessions).toBe(1);

		// 6. `project ls` lists only `falsim` (no duplicate for alias).
		const ls = await rpc<{ projects: Array<{ name: string }> }>(
			doName,
			"/hotbed.v1.ClusterService/ListProjects",
			{},
			admin,
		);
		expect(ls.status).toBe(200);
		expect(ls.data.projects.map((p) => p.name)).toContain("falsim");
		expect(ls.data.projects.map((p) => p.name)).not.toContain("falsum");

		// 7. Repo was renamed with aliases preserved.
		const repos = await rpc<{
			repos: Array<{ id: string; url: string; aliasIds?: string[]; aliasUrls?: string[] }>;
		}>(doName, "/hotbed.v1.ClusterService/ListRepos", {}, admin);
		expect(repos.status).toBe(200);
		const falsimRepo = repos.data.repos.find((r) => r.id === "falsim");
		expect(falsimRepo).toBeDefined();
		expect(falsimRepo?.url).toBe("https://github.com/semistrict/falsim.git");
		expect(falsimRepo?.aliasIds).toEqual(["falsum"]);
		expect(falsimRepo?.aliasUrls).toEqual(["github.com/semistrict/falsum"]);
		expect(repos.data.repos.find((r) => r.id === "falsum")).toBeUndefined();

		// 8. Old project name (`falsum`) still resolves in GetProject, BoardRead, and ListMemories.
		const viaAlias = await rpc<{ name: string }>(
			doName,
			"/hotbed.v1.ClusterService/GetProject",
			{ name: "falsum" },
			admin,
		);
		expect(viaAlias.status).toBe(200);
		expect(viaAlias.data.name).toBe("falsim");

		const boardNew = await rpc<{ threads?: Array<{ message?: { project: string } }> }>(
			doName,
			"/hotbed.v1.BoardService/ListBoardThreads",
			{ project: "falsim" },
			admin,
		);
		expect(boardNew.status).toBe(200);
		expect(boardNew.data.threads).toHaveLength(1);
		expect(boardNew.data.threads?.[0]?.message?.project).toBe("falsim");

		const boardAlias = await rpc<{ threads?: Array<{ message?: { project: string } }> }>(
			doName,
			"/hotbed.v1.BoardService/ListBoardThreads",
			{ project: "falsum" },
			admin,
		);
		expect(boardAlias.status).toBe(200);
		expect(boardAlias.data.threads).toHaveLength(1);
		expect(boardAlias.data.threads?.[0]?.message?.project).toBe("falsim");

		const memsNew = await rpc<{ memories?: Array<{ content?: { slug: string } }> }>(
			doName,
			"/hotbed.v1.MemoryService/ListMemories",
			{ project: "falsim" },
			admin,
		);
		expect(memsNew.status).toBe(200);
		expect(memsNew.data.memories?.map((m) => m.content?.slug)).toContain("falsum-note");

		const memsAlias = await rpc<{ memories?: Array<{ content?: { slug: string } }> }>(
			doName,
			"/hotbed.v1.MemoryService/ListMemories",
			{ project: "falsum" },
			admin,
		);
		expect(memsAlias.status).toBe(200);
		expect(memsAlias.data.memories?.map((m) => m.content?.slug)).toContain("falsum-note");

		// 9. Sessions started from EITHER old or new remote resolve to `falsim` (no duplicate project).
		const sOld = await rpc<{ project: string }>(
			doName,
			"/hotbed.v1.SessionService/StartSession",
			{
				id: "old-checkout",
				agent: "codex",
				remote: "https://github.com/semistrict/falsum.git",
			},
			admin,
		);
		expect(sOld.status).toBe(200);
		expect(sOld.data.project).toBe("falsim");

		const sNew = await rpc<{ project: string }>(
			doName,
			"/hotbed.v1.SessionService/StartSession",
			{
				id: "new-checkout",
				agent: "codex",
				remote: "git@github.com:semistrict/falsim.git",
			},
			admin,
		);
		expect(sNew.status).toBe(200);
		expect(sNew.data.project).toBe("falsim");

		// 10. Next worker heartbeat receives HostedProject `falsim` with aliases=["falsum"]
		// and repo `falsim` with aliasIds=["falsum"], and even if the worker still reports
		// its pre-rename heldBase under `falsum`, it is canonicalized under `falsim`.
		const hb = await rpc<{
			projects?: Array<{
				name: string;
				aliases?: string[];
				repos?: Array<{ id: string; aliasIds?: string[] }>;
			}>;
			sharedBases?: Array<{
				cell?: { project: string; baseId: string };
				repos?: Record<string, string>;
				repoTrees?: Record<string, string>;
			}>;
		}>(
			doName,
			"/hotbed.v1.ClusterService/Heartbeat",
			{
				clusterId,
				resources: {
					os: "linux",
					arch: "amd64",
					cpus: 16,
					memoryBytes: String(16 * 1024 * 1024 * 1024),
					runtimes: ["vm"],
					version: "dev (test)",
				},
				heldBases: [
					{
						cell: {
							tenant: tenantId.toString(),
							cell: "222222222",
							version: "333333333",
							baseId: "falsum-vm-cap-late",
							project: "falsum",
							arch: "amd64",
							runtime: "vm",
						},
						repos: { falsum: "cafebabe" },
					},
				],
			},
			workerCaller,
		);
		expect(hb.status).toBe(200);
		const hp = hb.data.projects?.find((p) => p.name === "falsim");
		expect(hp).toBeDefined();
		expect(hp?.aliases).toEqual(["falsum"]);
		expect(hp?.repos?.map((r) => r.id)).toEqual(["falsim"]);
		expect(hp?.repos?.[0]?.aliasIds).toEqual(["falsum"]);

		await runInDurableObject(stub, (instance: ControllerDO) => {
			const store = (instance as unknown as { store: ControllerStore }).store;
			const sb = store.cladefs.latestSharedBase("falsim", "amd64", tenantId, "vm");
			expect(sb).toBeDefined();
			expect(sb?.cell?.baseId).toBe("falsum-vm-cap-late");
			expect(sb?.cell?.project).toBe("falsim");
			expect(sb?.repos).toEqual({ falsim: "cafebabe" });
			expect(store.cladefs.latestSharedBase("falsum", "amd64", tenantId, "vm")).toBeUndefined();
		});

		// 11. Refuses collision with another project name, and supports --merge-empty
		// for absorbing an auto-created empty stub project (while refusing non-empty targets).
		expect(
			(await rpc(doName, "/hotbed.v1.ClusterService/AddProject", { name: "taken" }, admin)).status,
		).toBe(200);
		expect(
			(
				await rpc(
					doName,
					"/hotbed.v1.BoardService/CreateBoardTask",
					{ project: "taken", text: "# Not empty" },
					admin,
				)
			).status,
		).toBe(200);
		const collide = await rpc<{ message?: string }>(
			doName,
			"/hotbed.v1.ClusterService/RenameProject",
			{ name: "falsim", newName: "taken" },
			admin,
		);
		expect(collide.status).not.toBe(200);
		expect(collide.data.message).toMatch(/already exists/i);
		const mergeNonEmpty = await rpc<{ message?: string }>(
			doName,
			"/hotbed.v1.ClusterService/RenameProject",
			{ name: "falsim", newName: "taken", mergeEmpty: true },
			admin,
		);
		expect(mergeNonEmpty.status).not.toBe(200);
		expect(mergeNonEmpty.data.message).toMatch(/not empty/i);

		// Auto-created empty stub with an ended session can be absorbed via --merge-empty.
		const stubSess = await rpc<{ id: string; project: string }>(
			doName,
			"/hotbed.v1.SessionService/StartSession",
			{
				id: "stub-ended",
				agent: "codex",
				remote: "https://github.com/semistrict/falsim2.git",
			},
			admin,
		);
		expect(stubSess.status).toBe(200);
		expect(stubSess.data.project).toBe("falsim2");
		expect(
			(await rpc(doName, "/hotbed.v1.SessionService/EndSession", { id: "stub-ended" }, admin))
				.status,
		).toBe(200);
		const merged = await rpc<{ name: string; repos: string[]; openBoardTasks?: number }>(
			doName,
			"/hotbed.v1.ClusterService/RenameProject",
			{
				name: "falsim",
				newName: "falsim2",
				repoUrl: "https://github.com/semistrict/falsim2.git",
				mergeEmpty: true,
			},
			admin,
		);
		expect(merged.status).toBe(200);
		expect(merged.data.name).toBe("falsim2");
		expect(merged.data.repos).toEqual(["github.com/semistrict/falsim2"]);
		expect(merged.data.openBoardTasks).toBe(1);
	});
});
