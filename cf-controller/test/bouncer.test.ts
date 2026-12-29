import { env } from "cloudflare:test";
import { create } from "@bufbuild/protobuf";
import { createClient, type Interceptor } from "@connectrpc/connect";
import { createFetchClient } from "@connectrpc/connect/protocol";
import { createTransport } from "@connectrpc/connect/protocol-connect";
import { afterEach, beforeEach, describe, expect, it } from "vite-plus/test";
import { isControllerAuthCookie, stripControllerAuthCookies } from "../src/auth.ts";
import type { ControllerEnv } from "../src/controller-do.ts";
import { handleGcRoute } from "../src/gc.ts";
import {
	ClusterService,
	HeartbeatRequestSchema,
	RepoSchema,
	ResourcesSchema,
} from "../src/gen/hotbed/v1/hotbed_pb.ts";
import worker from "../src/index.ts";
import { FAKE_ISSUER, startFakeBouncer, type FakeBouncer } from "./fake-bouncer.ts";

// The controller as a Bouncer web app, end to end against a fake Bouncer:
// device login (the CLI's token mode) and browser sign-in, routing each
// organization to its own ControllerDO, organization management, and the
// move of organizations from their WorkOS-era IDs.

const ORIGIN = "https://controller.test";
const OWNER_TOKEN = "test-owner-secret";

let bouncer: FakeBouncer;

function makeEnv(overrides: Partial<ControllerEnv> = {}): ControllerEnv {
	return {
		...(env as unknown as ControllerEnv),
		OWNER_TOKEN,
		JOIN_TOKEN: "",
		BOUNCER_ORIGIN: ORIGIN,
		BOUNCER_ORIGIN_SEED: bouncer.seed,
		BOUNCER_ISSUER: FAKE_ISSUER,
		BOUNCER_ADMINS: "owner@example.test",
		DEFAULT_ORG_ID: "",
		ORG_ID_ALIASES: "",
		ALLOW_LOCAL_REPOS: "1",
		...overrides,
	};
}

function call(testEnv: ControllerEnv, path: string, init?: RequestInit): Promise<Response> {
	return worker.fetch(new Request(`${ORIGIN}${path}`, init), testEnv);
}

function rpc(testEnv: ControllerEnv, token: string, headers: Record<string, string> = {}) {
	const auth: Interceptor = (next) => async (req) => {
		req.header.set("Authorization", `Bearer ${token}`);
		for (const [k, v] of Object.entries(headers)) req.header.set(k, v);
		return next(req);
	};
	return createClient(
		ClusterService,
		createTransport({
			httpClient: createFetchClient((input, init) =>
				worker.fetch(new Request(input, init), testEnv),
			),
			baseUrl: ORIGIN,
			useBinaryFormat: true,
			interceptors: [auth],
			sendCompression: null,
			acceptCompression: [],
			compressMinBytes: 0,
			readMaxBytes: 0xffffffff,
			writeMaxBytes: 0xffffffff,
		}),
	);
}

function setCookies(res: Response): string[] {
	return res.headers.getSetCookie();
}

function cookieHeader(setCookie: string[]): string {
	return setCookie.map((c) => c.split(";")[0]).join("; ");
}

function cookieName(setCookie: string): string {
	return setCookie.slice(0, setCookie.indexOf("="));
}

/** Signs sub in through the controller's device login (what `hotbed login` does): its token-mode session. */
async function deviceLogin(testEnv: ControllerEnv, sub: string, orgId?: string): Promise<string> {
	const start = await call(testEnv, "/auth/device/start", { method: "POST" });
	expect(start.status).toBe(200);
	const { user_code, device_token } = (await start.json()) as {
		user_code: string;
		device_token: string;
	};
	const poll = () =>
		call(testEnv, "/auth/device/poll", {
			method: "POST",
			headers: { "Content-Type": "application/json" },
			body: JSON.stringify({ device_token, mode: "token" }),
		});
	expect(((await (await poll()).json()) as { status: string }).status).toBe("pending");
	bouncer.approveDevice(user_code, sub, orgId);
	const approved = (await (await poll()).json()) as { status: string; session: string };
	expect(approved.status).toBe("approved");
	expect(approved.session.startsWith("bws1.")).toBe(true);
	return approved.session;
}

/** Signs sub in through the browser flow (/auth/login, Bouncer, /auth/callback): the cookies it sets. */
async function browserLogin(
	testEnv: ControllerEnv,
	sub: string,
	orgId?: string,
	returnTo = "/",
): Promise<{ cookies: string[]; landing: string }> {
	const login = await call(testEnv, `/auth/login?return_to=${encodeURIComponent(returnTo)}`, {
		redirect: "manual",
	});
	expect(login.status).toBe(302);
	const authorize = new URL(login.headers.get("Location")!);
	expect(authorize.origin + authorize.pathname).toBe(`${FAKE_ISSUER}/oauth/authorize`);
	const state = authorize.searchParams.get("state")!;
	const stateCookies = setCookies(login);
	const code = bouncer.issueCode(sub, orgId);
	const callback = await call(
		testEnv,
		`/auth/callback?code=${encodeURIComponent(code)}&state=${encodeURIComponent(state)}`,
		{ headers: { Cookie: cookieHeader(stateCookies) }, redirect: "manual" },
	);
	expect(callback.status).toBe(302);
	return {
		cookies: [...stateCookies, ...setCookies(callback)],
		landing: callback.headers.get("Location")!,
	};
}

function sessionCookie(cookies: string[]): string {
	const session = cookies.filter((c) => cookieName(c).endsWith("bouncer_session")).at(-1);
	expect(session).toBeTruthy();
	return session!.split(";")[0];
}

describe("sign-in with Bouncer", () => {
	beforeEach(async () => {
		bouncer = await startFakeBouncer(ORIGIN);
		bouncer.addUser("usr_alice", { username: "alice" });
		bouncer.addUser("usr_bob", { username: "bob" });
		bouncer.addUser("usr_carol", { username: "carol" });
		bouncer.addOrg("org_acme", "Acme", { usr_alice: "admin", usr_bob: "member" });
		bouncer.addOrg("org_globex", "Globex", { usr_carol: "admin" });
	});

	afterEach(() => {
		bouncer.restore();
	});

	it("serves the controller's bouncer.json and sign-in routes from the SDK", async () => {
		const testEnv = makeEnv();
		const doc = await call(testEnv, "/.well-known/bouncer.json");
		expect(doc.status).toBe(200);
		expect(((await doc.json()) as { origin: string }).origin).toBe(ORIGIN);
		// Without Bouncer, /auth/login is the owner-token form and bouncer.json is not served.
		const plain = makeEnv({ BOUNCER_ORIGIN_SEED: "" });
		expect((await call(plain, "/auth/login")).headers.get("Content-Type")).toContain("text/html");
		expect((await call(plain, "/.well-known/bouncer.json")).status).not.toBe(200);
	});

	it("routes each organization to its own controller, for several users of one organization", async () => {
		const testEnv = makeEnv();
		const alice = rpc(testEnv, await deviceLogin(testEnv, "usr_alice", "org_acme"), {
			"X-Hotbed-Host": "alice-laptop",
		});
		const bob = rpc(testEnv, await deviceLogin(testEnv, "usr_bob", "org_acme"));
		const carol = rpc(testEnv, await deviceLogin(testEnv, "usr_carol", "org_globex"));

		await alice.putRepo({
			repo: create(RepoSchema, {
				id: "acme-app",
				url: "https://github.com/acme/app.git",
				branch: "main",
			}),
		});
		const aliceNodes = await alice.listNodes({});
		expect((await bob.listNodes({})).clusterId).toBe(aliceNodes.clusterId);
		expect((await bob.listRepos({})).repos.map((r) => r.id)).toEqual(["acme-app"]);
		expect((await carol.listNodes({})).clusterId).not.toBe(aliceNodes.clusterId);
		expect((await carol.listRepos({})).repos).toEqual([]);

		// Forged internal identity headers are stripped at the edge.
		const spoofed = await call(testEnv, "/hotbed.v1.ClusterService/ListNodes", {
			method: "POST",
			headers: {
				"Content-Type": "application/json",
				"X-Hotbed-Internal-Org": "org_acme",
				"X-Hotbed-Internal-Auth": JSON.stringify({
					role: "owner",
					login: "mallory",
					orgId: "org_acme",
				}),
			},
			body: "{}",
		});
		expect(spoofed.status).toBe(403);
	});

	it("tells who is signed in, with their username, organization and organizations", async () => {
		const testEnv = makeEnv();
		const session = await deviceLogin(testEnv, "usr_bob", "org_acme");
		bouncer.addOrg("org_side", "Side project", { usr_bob: "admin" });
		const me = await call(testEnv, "/auth/me", { headers: { Authorization: `Bearer ${session}` } });
		expect(me.status).toBe(200);
		expect(await me.json()).toEqual({
			authenticated: true,
			authMethod: "bouncer-token",
			orgsEnabled: true,
			user: { id: "usr_bob", login: "bob", name: "bob" },
			organization: { id: "org_acme", name: "Acme", role: "member" },
			organizations: [
				{ id: "org_acme", name: "Acme", role: "member" },
				{ id: "org_side", name: "Side project", role: "admin" },
			],
		});

		// The caller the controller records is the user's username, never an email.
		const check = await call(testEnv, "/auth/check", {
			headers: { Authorization: `Bearer ${session}` },
		});
		expect(await check.json()).toMatchObject({
			login: "bob",
			userId: "usr_bob",
			orgId: "org_acme",
			orgRole: "member",
		});

		// A token that is no session at all is refused.
		const forged = await call(testEnv, "/auth/me", {
			headers: { Authorization: "Bearer bws1.forged" },
		});
		expect(forged.status).toBe(401);
	});

	it("refreshes and switches a token-mode session, and ends it once Bouncer refuses", async () => {
		const testEnv = makeEnv();
		const session = await deviceLogin(testEnv, "usr_alice");
		// Signed in without an organization: the controller's APIs are refused until one is selected.
		await expect(rpc(testEnv, session).listNodes({})).rejects.toThrow(
			/no active organization selected/,
		);

		const switched = await call(testEnv, "/auth/switch-org", {
			method: "POST",
			headers: { Authorization: `Bearer ${session}`, "Content-Type": "application/json" },
			body: JSON.stringify({ organization_id: "org_acme" }),
		});
		expect(switched.status).toBe(200);
		const inAcme = ((await switched.json()) as { session: string }).session;
		expect((await rpc(testEnv, inAcme).listNodes({})).clusterId).toBeTruthy();

		// Not a member: refused, and the session stays as it was.
		const refused = await call(testEnv, "/auth/switch-org", {
			method: "POST",
			headers: { Authorization: `Bearer ${inAcme}`, "Content-Type": "application/json" },
			body: JSON.stringify({ organization_id: "org_globex" }),
		});
		expect(refused.status).toBe(403);

		const refreshed = await call(testEnv, "/auth/refresh", {
			method: "POST",
			headers: { Authorization: `Bearer ${inAcme}` },
		});
		expect(refreshed.status).toBe(200);
		const next = ((await refreshed.json()) as { session: string }).session;
		bouncer.revoke("usr_alice");
		const ended = await call(testEnv, "/auth/refresh", {
			method: "POST",
			headers: { Authorization: `Bearer ${next}` },
		});
		expect(ended.status).toBe(401);
	});

	it("signs a browser in, gates the Cockpit on its session and organization, and refuses cross-site requests", async () => {
		const testEnv = makeEnv();
		// Signed out: the Cockpit sends the browser to sign in.
		const signedOut = await call(testEnv, "/nodes", {
			headers: { Accept: "text/html" },
			redirect: "manual",
		});
		expect(signedOut.status).toBe(302);
		expect(signedOut.headers.get("Location")).toBe(`${ORIGIN}/auth/login?return_to=%2Fnodes`);

		// Signed in with no organization: the Cockpit sends the browser to choose or create one.
		const noOrg = await browserLogin(testEnv, "usr_alice", undefined, "/nodes");
		expect(noOrg.landing).toBe(`${ORIGIN}/nodes`);
		const picker = await call(testEnv, "/nodes", {
			headers: { Accept: "text/html", Cookie: sessionCookie(noOrg.cookies) },
			redirect: "manual",
		});
		expect(picker.headers.get("Location")).toBe(`${ORIGIN}/auth/orgs?return_to=%2Fnodes`);
		const page = await call(testEnv, "/auth/orgs?return_to=%2Fnodes", {
			headers: { Cookie: sessionCookie(noOrg.cookies) },
		});
		const html = await page.text();
		expect(html).toContain("Signed in as alice");
		expect(html).toContain("Acme");
		expect(html).not.toContain("Globex");

		// Choosing an organization (the page's form) moves the session into it.
		const choose = await call(testEnv, "/auth/switch-org", {
			method: "POST",
			headers: {
				Cookie: sessionCookie(noOrg.cookies),
				Origin: ORIGIN,
				"Content-Type": "application/x-www-form-urlencoded",
			},
			body: new URLSearchParams({ organization_id: "org_acme", return_to: "/nodes" }).toString(),
			redirect: "manual",
		});
		expect(choose.status).toBe(303);
		expect(new URL(choose.headers.get("Location")!, ORIGIN).toString()).toBe(`${ORIGIN}/nodes`);
		const inAcme = sessionCookie(setCookies(choose));
		const cockpit = await call(testEnv, "/", { headers: { Accept: "text/html", Cookie: inAcme } });
		expect(cockpit.status).toBe(200);

		// The session cookie reaches the controller's APIs from its own pages only.
		const sameSite = await call(testEnv, "/hotbed.v1.ClusterService/ListNodes", {
			method: "POST",
			headers: { Cookie: inAcme, "Content-Type": "application/json", Origin: ORIGIN },
			body: "{}",
		});
		expect(sameSite.status).toBe(200);
		const crossSite = await call(testEnv, "/hotbed.v1.ClusterService/ListNodes", {
			method: "POST",
			headers: { Cookie: inAcme, "Content-Type": "application/json", Origin: "https://evil.test" },
			body: "{}",
		});
		expect(crossSite.status).not.toBe(200);
	});

	it("never lets a sign-in cookie through the workspace proxy", async () => {
		// Every cookie the sign-in flow sets on the controller's origin, which /proxy/* shares.
		const testEnv = makeEnv();
		const { cookies } = await browserLogin(testEnv, "usr_alice", "org_acme");
		const names = cookies.map(cookieName);
		expect(names.length).toBeGreaterThanOrEqual(2);
		for (const name of names) expect(isControllerAuthCookie(name), name).toBe(true);
		expect(stripControllerAuthCookies(`${cookieHeader(cookies)}; app=1`)).toBe("app=1");
		// And the owner-token sign-in's cookie.
		const plain = makeEnv({ BOUNCER_ORIGIN_SEED: "" });
		const owner = await call(plain, "/auth/login", {
			method: "POST",
			headers: { "Content-Type": "application/x-www-form-urlencoded", Origin: ORIGIN },
			body: new URLSearchParams({ token: OWNER_TOKEN }).toString(),
			redirect: "manual",
		});
		for (const c of setCookies(owner)) expect(isControllerAuthCookie(cookieName(c)), c).toBe(true);
	});

	it("creates organizations, and lets their admins invite and remove members, revoking a removed member's API tokens", async () => {
		const testEnv = makeEnv();
		const aliceNoOrg = await deviceLogin(testEnv, "usr_alice");
		const created = await call(testEnv, "/auth/org/create", {
			method: "POST",
			headers: { Authorization: `Bearer ${aliceNoOrg}`, "Content-Type": "application/json" },
			body: JSON.stringify({ name: "Initech" }),
		});
		expect(created.status).toBe(201);
		const org = (
			(await created.json()) as { organization: { id: string; name: string; role: string } }
		).organization;
		expect(org).toMatchObject({ name: "Initech", role: "admin" });
		expect(bouncer.members(org.id)).toEqual([{ sub: "usr_alice", role: "admin" }]);

		const alice = await deviceLogin(testEnv, "usr_alice", "org_acme");
		const bob = await deviceLogin(testEnv, "usr_bob", "org_acme");
		const asAlice = { Authorization: `Bearer ${alice}`, "Content-Type": "application/json" };
		const asBob = { Authorization: `Bearer ${bob}`, "Content-Type": "application/json" };

		const invite = await call(testEnv, "/auth/org/invite", {
			method: "POST",
			headers: asAlice,
			body: JSON.stringify({ email: "dave@example.test", role: "viewer" }),
		});
		expect(invite.status).toBe(201);
		const invitation = (
			(await invite.json()) as { invitation: { id: string; hint: string; role: string } }
		).invitation;
		expect(invitation).toMatchObject({ hint: "d***@example.test", role: "viewer" });

		// A member is no admin: Bouncer refuses their invitations.
		const bobInvite = await call(testEnv, "/auth/org/invite", {
			method: "POST",
			headers: asBob,
			body: JSON.stringify({ email: "eve@example.test" }),
		});
		expect(bobInvite.status).toBe(403);

		const aliceView = (await (
			await call(testEnv, "/auth/org/members", { headers: asAlice })
		).json()) as {
			members: Array<{ id: string; userId: string; login: string; role: string; you: boolean }>;
			invitations: Array<{ id: string }>;
		};
		expect(aliceView.members.map((m) => [m.userId, m.login, m.role, m.you])).toEqual([
			["usr_alice", "alice", "admin", true],
			["usr_bob", "bob", "member", false],
		]);
		expect(aliceView.invitations.map((i) => i.id)).toEqual([invitation.id]);
		// Members see the members, not the pending invitations.
		const bobView = (await (
			await call(testEnv, "/auth/org/members", { headers: asBob })
		).json()) as {
			invitations: unknown[];
		};
		expect(bobView.invitations).toEqual([]);

		const revokeInvite = await call(testEnv, `/auth/org/invitations/${invitation.id}`, {
			method: "DELETE",
			headers: asAlice,
		});
		expect(revokeInvite.status).toBe(200);
		expect(
			(
				await call(testEnv, "/auth/org/invitations/%E0%A4%A", {
					method: "DELETE",
					headers: asAlice,
				})
			).status,
		).toBe(400);

		// Bob mints an API token; removing him from the organization revokes it.
		const minted = await call(testEnv, "/admin/api-tokens", {
			method: "POST",
			headers: asBob,
			body: JSON.stringify({ name: "bob-ci" }),
		});
		expect(minted.status).toBe(201);
		const apiToken = (await minted.json()) as { token: string; login: string; userId: string };
		expect(apiToken).toMatchObject({ login: "bob", userId: "usr_bob" });
		expect(apiToken.token.startsWith("hbu_org_acme.")).toBe(true);
		await expect(rpc(testEnv, apiToken.token).listNodes({})).resolves.toBeTruthy();

		const bobMember = aliceView.members.find((m) => m.userId === "usr_bob")!;
		const self = aliceView.members.find((m) => m.you)!;
		expect(
			(await call(testEnv, `/auth/org/members/${self.id}`, { method: "DELETE", headers: asAlice }))
				.status,
		).toBe(400);
		const removed = await call(testEnv, `/auth/org/members/${bobMember.id}`, {
			method: "DELETE",
			headers: asAlice,
		});
		expect(removed.status).toBe(200);
		expect(bouncer.members("org_acme").map((m) => m.sub)).toEqual(["usr_alice"]);
		await expect(rpc(testEnv, apiToken.token).listNodes({})).rejects.toThrow(
			/invalid bearer token/,
		);
	});

	it("lets the cluster's admins set up an organization that everyone at an email domain joins", async () => {
		const testEnv = makeEnv();
		bouncer.addUser("usr_dan", { username: "dan", email: "dan@langchain.test" });
		bouncer.addUser("usr_eve", { username: "eve", email: "eve@langchain.test" });
		bouncer.addUser("usr_owner", {
			username: "owner",
			email: "owner@example.test",
			appAdmin: true,
		});
		const create = (headers: Record<string, string>, body: unknown) =>
			call(testEnv, "/auth/org/create", {
				method: "POST",
				headers: { ...headers, "Content-Type": "application/json" },
				body: JSON.stringify(body),
			});
		const langchain = {
			name: "LangChain",
			domains: ["langchain.test"],
			admin: "dan@langchain.test",
		};

		// Only the cluster's admins set one up: not a user who is no Bouncer admin of the app.
		const alice = await deviceLogin(testEnv, "usr_alice", "org_acme");
		expect((await create({ Authorization: `Bearer ${alice}` }, langchain)).status).toBe(401);

		// OWNER_TOKEN does, created as the app: nobody is a member until they sign in.
		const created = await create({ Authorization: `Bearer ${OWNER_TOKEN}` }, langchain);
		expect(created.status).toBe(201);
		const { organization } = (await created.json()) as { organization: { id: string } };
		expect(bouncer.org(organization.id)).toEqual({
			name: "LangChain",
			domains: ["langchain.test"],
			autoJoinDomains: true,
			adminEmail: "dan@langchain.test",
		});
		expect(bouncer.members(organization.id)).toEqual([]);

		// Everyone at the domain lands in that same organization when they sign in, its named admin as admin.
		const me = async (sub: string) => {
			const session = await deviceLogin(testEnv, sub, organization.id);
			const res = await call(testEnv, "/auth/me", {
				headers: { Authorization: `Bearer ${session}` },
			});
			return ((await res.json()) as { organization: { id: string; role: string } }).organization;
		};
		expect(await me("usr_dan")).toMatchObject({ id: organization.id, role: "admin" });
		expect(await me("usr_eve")).toMatchObject({ id: organization.id, role: "member" });

		// A Bouncer admin of the app may set one up too, from their own session.
		const owner = await deviceLogin(testEnv, "usr_owner");
		const byAdmin = await create(
			{ Authorization: `Bearer ${owner}` },
			{ name: "Initech", domains: ["initech.test"] },
		);
		expect(byAdmin.status).toBe(201);
	});

	it("keeps an organization's controller, workers and tokens across the move from its legacy ID", async () => {
		// Before: the organization is org_legacy (its WorkOS ID), and its worker joined with tokens naming it.
		const before = makeEnv();
		const ownerHeaders = {
			Authorization: `Bearer ${OWNER_TOKEN}`,
			"X-Hotbed-Org-Id": "org_legacy",
			"Content-Type": "application/json",
		};
		const jt = await call(before, "/admin/join-tokens", {
			method: "POST",
			headers: ownerHeaders,
			body: JSON.stringify({ label: "fleet" }),
		});
		expect(jt.status).toBe(201);
		const joinToken = ((await jt.json()) as { token: string }).token;
		expect(joinToken.startsWith("hbj_org_legacy.")).toBe(true);
		const joined = await rpc(before, joinToken, {
			"X-Hotbed-Node-Id": "node-legacy-1",
			"X-Hotbed-Host": "legacy-box",
		}).join({});
		expect(joined.workerToken.startsWith("hbw_org_legacy.")).toBe(true);

		// After: Bouncer knows it as org_moved, and ORG_ID_ALIASES maps the legacy ID to it.
		bouncer.addOrg("org_moved", "Moved", { usr_alice: "admin" });
		const after = makeEnv({ ORG_ID_ALIASES: "org_legacy=org_moved" });
		const worker = rpc(after, joined.workerToken, {
			"X-Hotbed-Node-Id": "node-legacy-1",
			"X-Hotbed-Host": "legacy-box",
		});
		await expect(
			worker.heartbeat(
				create(HeartbeatRequestSchema, {
					clusterId: joined.clusterId,
					resources: create(ResourcesSchema, { arch: "amd64", cpus: 4, memoryBytes: BigInt(8e9) }),
				}),
			),
		).resolves.toBeTruthy();
		const alice = rpc(after, await deviceLogin(after, "usr_alice", "org_moved"));
		const nodes = await alice.listNodes({});
		expect(nodes.clusterId).toBe(joined.clusterId);
		expect(nodes.nodes.map((n) => n.hostname)).toContain("legacy-box");
		// The controller now reports its organization by its current ID.
		const health = await call(after, "/healthz", {
			headers: { Authorization: `Bearer ${OWNER_TOKEN}`, "X-Hotbed-Org-Id": "org_moved" },
		});
		expect(((await health.json()) as { orgId: string }).orgId).toBe("org_moved");
		// And new tokens name it.
		const jt2 = await call(after, "/admin/join-tokens", {
			method: "POST",
			headers: { ...ownerHeaders, "X-Hotbed-Org-Id": "org_moved" },
			body: JSON.stringify({ label: "fleet-2" }),
		});
		expect(((await jt2.json()) as { token: string }).token.startsWith("hbj_org_moved.")).toBe(true);
	});

	it("does not leak or pin an organization's controller with a forged org-scoped token", async () => {
		const testEnv = makeEnv();
		const carol = rpc(testEnv, await deviceLogin(testEnv, "usr_carol", "org_globex"));
		const globexNodes = await carol.listNodes({});
		const forgedHealth = await call(testEnv, "/healthz", {
			headers: { Authorization: "Bearer hbu_org_globex.0000000000000000deadbeef" },
		});
		const body = (await forgedHealth.json()) as { clusterId: string; orgId?: string };
		expect(body.clusterId).not.toBe(globexNodes.clusterId);
		expect(body.orgId).not.toBe("org_globex");

		const unauthed = await call(testEnv, "/hotbed.v1.ClusterService/ListNodes", {
			method: "POST",
			headers: {
				Authorization: "Bearer hbu_org_unauthed_spawn.0000000000000000deadbeef",
				"Content-Type": "application/json",
			},
			body: "{}",
		});
		expect(unauthed.status).toBe(403);
		expect(
			(await testEnv.CONTROLLER.getByName("org:org_unauthed_spawn").getHealth()).orgId,
		).toBeUndefined();
	});

	it("restricts cluster GC to organization admins", async () => {
		const testEnv = makeEnv({ DEFAULT_ORG_ID: "org_acme" });
		const stray = "tenants/0000000000000/cells/000000000000b/e/0000000000001/seg/0000000000000";
		await testEnv.GC_BUCKET.put(
			"metadata.json",
			JSON.stringify({ format: 1, storage: 14, storage_versions: [14] }),
		);
		await testEnv.GC_BUCKET.put(stray, new Uint8Array([1]));
		const gc = async (token: string, path: string) => {
			const req = new Request(`${ORIGIN}${path}`, {
				method: "POST",
				headers: { Authorization: `Bearer ${token}` },
			});
			return handleGcRoute(req, new URL(req.url), testEnv);
		};
		const bob = await deviceLogin(testEnv, "usr_bob", "org_acme");
		for (const path of ["/api/gc/sweep", "/api/gc/cell/0/b"]) {
			expect((await gc(bob, path))?.status, path).toBe(403);
		}
		expect(await testEnv.GC_BUCKET.head(stray)).not.toBeNull();
		const alice = await deviceLogin(testEnv, "usr_alice", "org_acme");
		const res = await gc(alice, "/api/gc/cell/0/b");
		expect(res?.status).toBe(200);
		expect(await testEnv.GC_BUCKET.head(stray)).toBeNull();
	});

	// Board 16654: CLIs built before the Bouncer switch hit removed /auth/cli/*
	// endpoints and should see a clear update-and-login error instead of a bare 404.
	it("answers removed pre-Bouncer /auth/cli/* routes with 410 and an update suggestion", async () => {
		const testEnv = makeEnv();
		for (const path of ["/auth/cli/refresh", "/auth/cli/device/start", "/auth/cli/device/poll"]) {
			const res = await call(testEnv, path, {
				method: "POST",
				headers: { "Content-Type": "application/json" },
				body: "{}",
			});
			expect(res.status, path).toBe(410);
			const body = (await res.json()) as { code: string; message: string; suggestion: string };
			expect(body.code).toBe("NOT_AUTHORIZED");
			expect(body.message).toContain("predates Bouncer sign-in");
			expect(body.suggestion).toContain("hotbed login");
		}
	});

	// #20754: Browser requests arriving on a non-canonical host (e.g. *.workers.dev)
	// must redirect straight to BOUNCER_ORIGIN instead of setting an OAuth state
	// cookie on *.workers.dev (which fails with invalid_state on callback), while
	// API/worker/well-known routes stay served and advertise Hotbed-Origin.
	it("redirects non-canonical browser requests to BOUNCER_ORIGIN and advertises Hotbed-Origin on RPCs (#20754)", async () => {
		const testEnv = makeEnv();
		const workersDev = "https://hotbed-controller.example.workers.dev";
		for (const path of [
			"/commands/abc123?tab=logs",
			"/sessions/good-fish",
			"/",
			"/docs",
			"/auth/login?return_to=%2Fcommands%2Fabc123",
			"/auth/orgs?return_to=%2Fcommands%2Fabc123",
		]) {
			const res = await worker.fetch(
				new Request(`${workersDev}${path}`, {
					method: "GET",
					headers: { Accept: "text/html,application/xhtml+xml" },
				}),
				testEnv,
			);
			expect(res.status, path).toBe(302);
			expect(res.headers.get("Location"), path).toBe(`${ORIGIN}${path}`);
		}

		// Well-known, healthz, and Connect RPCs on *.workers.dev are NOT redirected.
		const wk = await worker.fetch(new Request(`${workersDev}/.well-known/bouncer.json`), testEnv);
		expect(wk.status).toBe(200);
		const hz = await worker.fetch(new Request(`${workersDev}/healthz`), testEnv);
		expect(hz.status).toBe(200);

		const token = await deviceLogin(testEnv, "usr_alice", "org_acme");
		const rpcRes = await worker.fetch(
			new Request(`${workersDev}/hotbed.v1.ClusterService/ListNodes`, {
				method: "POST",
				headers: {
					Authorization: `Bearer ${token}`,
					"Content-Type": "application/json",
				},
				body: "{}",
			}),
			testEnv,
		);
		expect(rpcRes.status).toBe(200);
		expect(rpcRes.headers.get("Hotbed-Origin")).toBe(ORIGIN);
	});
});
