import { env, SELF } from "cloudflare:test";
import { describe, expect, it } from "vitest";
import { INTERNAL_AUTH_HEADER, INTERNAL_ORG_HEADER, type CallerIdentity } from "../src/auth.ts";
import { VIEWER_ALLOWED_PROCEDURES } from "../src/connect-adapter.ts";
import type { ControllerEnv } from "../src/controller-do.ts";

function viewerCaller(orgId = "org_viewer_test"): CallerIdentity {
	return {
		role: "owner",
		nodeId: "user:usr_viewer_1",
		hostname: "viewer@acme.test",
		login: "viewer@acme.test",
		userId: "user_viewer_1",
		orgId,
		orgRole: "viewer",
		authMethod: "bouncer-token",
	};
}

function memberCaller(orgId = "org_viewer_test"): CallerIdentity {
	return {
		role: "owner",
		nodeId: "user:usr_member_1",
		hostname: "member@acme.test",
		login: "member@acme.test",
		userId: "user_member_1",
		orgId,
		orgRole: "member",
		authMethod: "bouncer-token",
	};
}

async function doFetch(doName: string, path: string, init: RequestInit = {}): Promise<Response> {
	const testEnv = env as unknown as ControllerEnv;
	const stub = testEnv.CONTROLLER.getByName(doName);
	return stub.handleHttpRequest(new Request(`https://controller.test${path}`, init));
}

function connectHeaders(caller: CallerIdentity) {
	return {
		"Content-Type": "application/json",
		[INTERNAL_AUTH_HEADER]: JSON.stringify(caller),
		[INTERNAL_ORG_HEADER]: caller.orgId,
	};
}

describe("viewer role enforcement", () => {
	const doName = "viewer-role-test";

	it("allows read-only ConnectRPC calls for viewer", async () => {
		const viewer = viewerCaller();
		for (const proc of [
			"/hotbed.v1.ClusterService/ListNodes",
			"/hotbed.v1.ClusterService/ListProjects",
			"/hotbed.v1.ClusterService/ListRepos",
			"/hotbed.v1.ClusterService/GetSnapshot",
			"/hotbed.v1.WorkspaceService/ListWorkspaces",
			"/hotbed.v1.QuestionService/ListQuestionProjects",
		]) {
			expect(VIEWER_ALLOWED_PROCEDURES.has(proc)).toBe(true);
			const res = await doFetch(doName, proc, {
				method: "POST",
				headers: connectHeaders(viewer),
				body: "{}",
			});
			expect(res.status, `${proc} should succeed for viewer`).toBe(200);
		}
		for (const proc of [
			"/hotbed.v1.SessionService/ListSessions",
			"/hotbed.v1.QuestionService/ListQuestions",
			"/hotbed.v1.MemoryService/ListMemories",
			"/hotbed.v1.SkillService/ListSkills",
			"/hotbed.v1.SkillService/GetSkill",
			"/hotbed.v1.SkillService/ShowSkill",
			"/hotbed.v1.ScheduleService/ListSchedules",
			"/hotbed.v1.ReviewService/ListReviews",
			"/hotbed.v1.ReviewService/GetWalkthrough",
			"/hotbed.v1.BoardService/ListBoardThreads",
			"/hotbed.v1.BoardService/ListBoardTasks",
			"/hotbed.v1.BoardService/ListBoardSchemas",
			"/hotbed.v1.BoardService/ListBoardActors",
		]) {
			expect(VIEWER_ALLOWED_PROCEDURES.has(proc)).toBe(true);
			const res = await doFetch(doName, proc, {
				method: "POST",
				headers: connectHeaders(viewer),
				body: "{}",
			});
			expect(res.status, `${proc} should not be forbidden for viewer`).not.toBe(403);
		}
	});

	it("enforces the same viewer restrictions on MCP tools", async () => {
		const response = await doFetch(doName, "/mcp", {
			method: "POST",
			headers: {
				...connectHeaders(viewerCaller()),
				Accept: "application/json, text/event-stream",
				"Mcp-Protocol-Version": "2026-07-28",
				"Mcp-Method": "tools/call",
				"Mcp-Name": "session_start",
			},
			body: JSON.stringify({
				jsonrpc: "2.0",
				id: 1,
				method: "tools/call",
				params: {
					name: "session_start",
					arguments: { project: "example" },
					_meta: {
						"io.modelcontextprotocol/protocolVersion": "2026-07-28",
						"io.modelcontextprotocol/clientInfo": { name: "test", version: "1" },
						"io.modelcontextprotocol/clientCapabilities": {},
					},
				},
			}),
		});
		expect(await response.json()).toMatchObject({
			result: {
				isError: true,
				content: [{ text: expect.stringContaining("viewer role is read-only") }],
			},
		});
	});

	it("denies mutating ConnectRPC calls for viewer", async () => {
		const viewer = viewerCaller();
		for (const proc of [
			"/hotbed.v1.ClusterService/AddProject",
			"/hotbed.v1.ClusterService/PutRepo",
			"/hotbed.v1.ClusterService/RetireNode",
			"/hotbed.v1.SessionService/StartSession",
			"/hotbed.v1.WorkspaceService/RunCommand",
			"/hotbed.v1.QuestionService/AddQuestions",
			"/hotbed.v1.MemoryService/ProposeMemory",
			"/hotbed.v1.SkillService/PutSkill",
			"/hotbed.v1.SkillService/DeleteSkill",
			"/hotbed.v1.ScheduleService/PutSchedule",
			"/hotbed.v1.ReviewService/RequestReview",
			"/hotbed.v1.ReviewService/SetWalkthrough",
			"/hotbed.v1.GitAuthService/MintGitToken",
			"/hotbed.v1.BoardService/PostBoardMessage",
			"/hotbed.v1.BoardService/CreateBoardTask",
			"/hotbed.v1.BoardService/ImportBoard",
			"/hotbed.v1.IssueService/ReportIssue",
			"/hotbed.v1.CloudService/UpdateCloudNode",
		]) {
			expect(VIEWER_ALLOWED_PROCEDURES.has(proc)).toBe(false);
			const res = await doFetch(doName, proc, {
				method: "POST",
				headers: connectHeaders(viewer),
				body: "{}",
			});
			expect(res.status, `${proc} should be forbidden for viewer`).toBe(403);
			const body = (await res.json()) as { message?: string };
			expect(body.message).toContain("viewer role is read-only");
		}
	});

	it("denies worker token minting and join token mutations for viewer, while allowing GET join-tokens", async () => {
		const viewer = viewerCaller();
		const member = memberCaller();

		// Viewer can list join tokens
		const listRes = await doFetch(doName, "/admin/join-tokens", {
			method: "GET",
			headers: connectHeaders(viewer),
		});
		expect(listRes.status).toBe(200);

		// Viewer cannot mint a join token
		const mintJoinRes = await doFetch(doName, "/admin/join-tokens", {
			method: "POST",
			headers: connectHeaders(viewer),
			body: JSON.stringify({ label: "blocked" }),
		});
		expect(mintJoinRes.status).toBe(403);

		// Member can mint a join token, viewer cannot revoke it
		const memberMint = await doFetch(doName, "/admin/join-tokens", {
			method: "POST",
			headers: connectHeaders(member),
			body: JSON.stringify({ label: "allowed" }),
		});
		expect(memberMint.status).toBe(201);
		const minted = (await memberMint.json()) as { id: string };

		const revokeRes = await doFetch(doName, `/admin/join-tokens/${minted.id}`, {
			method: "DELETE",
			headers: connectHeaders(viewer),
		});
		expect(revokeRes.status).toBe(403);

		// Viewer cannot mint a worker token
		const workerTokRes = await doFetch(doName, "/admin/worker-token", {
			method: "POST",
			headers: connectHeaders(viewer),
			body: JSON.stringify({ nodeId: "n1", hostname: "h1" }),
		});
		expect(workerTokRes.status).toBe(403);
	});

	it("preserves viewer role on personal API tokens minted by a viewer", async () => {
		const viewer = viewerCaller("org_viewer_api");
		const apiDo = "viewer-role-api-test";

		// Viewer mints a personal API token
		const createRes = await doFetch(apiDo, "/admin/api-tokens", {
			method: "POST",
			headers: connectHeaders(viewer),
			body: JSON.stringify({ name: "ci-readonly" }),
		});
		expect(createRes.status).toBe(201);
		const created = (await createRes.json()) as { token: string; orgRole: string };
		expect(created.orgRole).toBe("viewer");

		// Using that API token: read-only RPC succeeds, mutating RPC is denied
		const readRes = await doFetch(apiDo, "/hotbed.v1.ClusterService/ListNodes", {
			method: "POST",
			headers: {
				"Content-Type": "application/json",
				Authorization: `Bearer ${created.token}`,
			},
			body: "{}",
		});
		expect(readRes.status).toBe(200);

		const writeRes = await doFetch(apiDo, "/hotbed.v1.ClusterService/AddProject", {
			method: "POST",
			headers: {
				"Content-Type": "application/json",
				Authorization: `Bearer ${created.token}`,
			},
			body: "{}",
		});
		expect(writeRes.status).toBe(403);
	});

	it("lets a single-tenant owner (no organization role) revoke API tokens, as any org admin may", async () => {
		const testEnv = env as unknown as ControllerEnv;
		const stub = testEnv.CONTROLLER.getByName("viewer-role-revoke-test");
		const owner: CallerIdentity = { ...memberCaller(""), orgRole: "", authMethod: "bearer" };
		expect(await stub.revokeUserApiTokens({ caller: owner, orgId: "", userId: "user_x" })).toEqual({
			ok: true,
			revoked: 0,
		});
		const member = memberCaller("");
		expect(await stub.revokeUserApiTokens({ caller: member, orgId: "", userId: "user_x" })).toEqual(
			{
				ok: false,
				code: "NOT_AUTHORIZED",
				message: "organization admin required",
				status: 403,
			},
		);
	});

	it("SELF smoke check", async () => {
		const res = await SELF.fetch("https://controller.test/healthz");
		expect(res.status).toBe(200);
	});
});
