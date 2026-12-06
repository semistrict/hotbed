import { base64UrlEncode, generateOriginKeyPair } from "@bouncer/client";
import { ml_dsa65 } from "@noble/post-quantum/ml-dsa.js";
import { ml_kem768 } from "@noble/post-quantum/ml-kem.js";
import { vi } from "vite-plus/test";

// An in-memory Bouncer (bouncer.semistrict.com) for the controller's tests:
// the endpoints @bouncer/client calls, signing real ML-DSA-65 ID tokens, so
// the controller runs the SDK unmodified against it. Users, organizations
// and memberships are set up by the test; sign-ins are approved by it.

export const FAKE_ISSUER = "https://bouncer.fake";

interface FakeUser {
	sub: string;
	username: string;
	email: string;
	appAdmin: boolean;
}

interface FakeOrg {
	id: string;
	name: string;
	/** sub → membership. */
	members: Map<string, { id: string; role: string }>;
	invitations: Map<string, { id: string; email: string; role: string; state: string }>;
	/** Email domains whose users join at sign-in (with autoJoinDomains). */
	domains: string[];
	autoJoinDomains: boolean;
	/** The email the app named its admin (admin_email), who is admin once they sign in. */
	adminEmail: string;
}

interface Grant {
	sub: string;
	orgId: string | null;
}

export interface FakeBouncer {
	/** The origin key seed of the controller under test (BOUNCER_ORIGIN_SEED). */
	seed: string;
	addUser(sub: string, opts?: { username?: string; email?: string; appAdmin?: boolean }): void;
	addOrg(id: string, name: string, members: Record<string, string>): void;
	/** Approves the device login whose user code is userCode as sub, signed into orgId. */
	approveDevice(userCode: string, sub: string, orgId?: string): void;
	/** An authorization code for sub signed into orgId, for /auth/callback. */
	issueCode(sub: string, orgId?: string): string;
	/** Makes every token Bouncer mints for sub refuse (revoked, waitlisted). */
	revoke(sub: string): void;
	members(orgId: string): Array<{ sub: string; role: string }>;
	/** The organization as Bouncer holds it (domains, auto-join, named admin). */
	org(
		orgId: string,
	): { name: string; domains: string[]; autoJoinDomains: boolean; adminEmail: string } | undefined;
	/** Requests the controller made, as "METHOD /path". */
	calls: string[];
	/** Stops intercepting fetch. */
	restore(): void;
}

let keys: {
	sig: { publicJwk: Record<string, string>; secretKey: Uint8Array };
	kem: Record<string, string>;
	seed: string;
} | null = null;

async function fakeKeys() {
	if (keys) return keys;
	const sigSeed = crypto.getRandomValues(new Uint8Array(32));
	const sig = ml_dsa65.keygen(sigSeed);
	const kem = ml_kem768.keygen(crypto.getRandomValues(new Uint8Array(64)));
	keys = {
		sig: {
			publicJwk: {
				kty: "AKP",
				alg: "ML-DSA-65",
				use: "sig",
				kid: "fake-sig-1",
				pub: base64UrlEncode(sig.publicKey),
			},
			secretKey: sig.secretKey,
		},
		kem: {
			kty: "AKP",
			alg: "ML-KEM-768",
			use: "enc",
			kid: "fake-kem-1",
			pub: base64UrlEncode(kem.publicKey),
		},
		seed: (await generateOriginKeyPair()).seed,
	};
	return keys;
}

function json(body: unknown, status = 200): Response {
	return new Response(JSON.stringify(body), {
		status,
		headers: { "Content-Type": "application/json" },
	});
}

function oauthError(error: string, status = 400): Response {
	return json({ error, error_description: error }, status);
}

/** A form-encoded request body (read as bytes: workerd warns on .text() of a form). */
async function formOf(req: Request): Promise<URLSearchParams> {
	return new URLSearchParams(new TextDecoder().decode(await req.arrayBuffer()));
}

function random(prefix: string): string {
	return `${prefix}${base64UrlEncode(crypto.getRandomValues(new Uint8Array(18)))}`;
}

/**
 * Starts intercepting fetch to FAKE_ISSUER for a controller whose Bouncer
 * origin is origin. Call restore() in afterEach.
 */
export async function startFakeBouncer(origin: string): Promise<FakeBouncer> {
	const { sig, kem, seed } = await fakeKeys();
	const users = new Map<string, FakeUser>();
	const orgs = new Map<string, FakeOrg>();
	const revoked = new Set<string>();
	const codes = new Map<string, Grant>();
	const refreshTokens = new Map<string, Grant>();
	const devices = new Map<string, { userCode: string; grant: Grant | null }>();
	const calls: string[] = [];

	const roleIn = (sub: string, orgId: string | null): string | null =>
		orgId ? (orgs.get(orgId)?.members.get(sub)?.role ?? null) : null;

	const idToken = (grant: Grant): string => {
		const user = users.get(grant.sub);
		if (!user) throw new Error(`fake bouncer: unknown user ${grant.sub}`);
		const iat = Math.floor(Date.now() / 1000);
		const role = roleIn(grant.sub, grant.orgId) ?? "member";
		const org = grant.orgId ? orgs.get(grant.orgId) : undefined;
		const claims = {
			iss: FAKE_ISSUER,
			sub: grant.sub,
			aud: origin,
			iat,
			exp: iat + 3600,
			auth_time: iat,
			app_role: user.appAdmin ? "admin" : "member",
			role,
			roles: [role],
			permissions: [],
			waitlisted: false,
			preferred_username: user.username,
			...(org ? { org_id: org.id, org_name: org.name } : {}),
		};
		const enc = new TextEncoder();
		const h = base64UrlEncode(
			enc.encode(JSON.stringify({ alg: "ML-DSA-65", typ: "JWT", kid: sig.publicJwk.kid })),
		);
		const p = base64UrlEncode(enc.encode(JSON.stringify(claims)));
		const s = ml_dsa65.sign(enc.encode(`${h}.${p}`), sig.secretKey);
		return `${h}.${p}.${base64UrlEncode(s)}`;
	};

	/** Bouncer's auto-join at an approved sign-in: orgs listing the user's email domain take them in. */
	const provisionOrgs = (sub: string) => {
		const user = users.get(sub);
		const domain = user?.email.split("@")[1];
		if (!user || !domain) return;
		for (const org of orgs.values()) {
			if (!org.autoJoinDomains || !org.domains.includes(domain) || org.members.has(sub)) continue;
			const role = org.adminEmail === user.email ? "admin" : "member";
			org.members.set(sub, { id: random("om_"), role });
		}
	};

	const tokens = (grant: Grant): Response => {
		if (revoked.has(grant.sub)) return oauthError("invalid_grant");
		provisionOrgs(grant.sub);
		const refreshToken = random("brt_");
		refreshTokens.set(refreshToken, grant);
		return json({
			access_token: random("bat_"),
			token_type: "Bearer",
			expires_in: 3600,
			scope: "openid offline_access",
			id_token: idToken(grant),
			refresh_token: refreshToken,
		});
	};

	const tokenEndpoint = (form: URLSearchParams): Response => {
		switch (form.get("grant_type")) {
			case "client_credentials":
				return json({ access_token: "bapp_fake", token_type: "Bearer", expires_in: 600 });
			case "authorization_code": {
				const grant = codes.get(form.get("code") ?? "");
				if (!grant) return oauthError("invalid_grant");
				codes.delete(form.get("code") ?? "");
				return tokens(grant);
			}
			case "urn:ietf:params:oauth:grant-type:device_code": {
				const device = devices.get(form.get("device_code") ?? "");
				if (!device) return oauthError("expired_token");
				if (!device.grant) return oauthError("authorization_pending");
				devices.delete(form.get("device_code") ?? "");
				return tokens(device.grant);
			}
			case "refresh_token": {
				const grant = refreshTokens.get(form.get("refresh_token") ?? "");
				if (!grant) return oauthError("invalid_grant");
				const orgId = form.get("organization_id") || grant.orgId;
				if (orgId && !roleIn(grant.sub, orgId)) return oauthError("access_denied", 403);
				return tokens({ sub: grant.sub, orgId });
			}
			default:
				return oauthError("unsupported_grant_type");
		}
	};

	const orgView = (org: FakeOrg) => ({
		object: "organization",
		id: org.id,
		name: org.name,
		slug: org.id,
		domains: org.domains,
		auto_join_domains: org.autoJoinDomains,
		metadata: {},
		created_at: 0,
		updated_at: 0,
	});

	const memberView = (org: FakeOrg, sub: string, m: { id: string; role: string }) => ({
		object: "organization_membership",
		id: m.id,
		organization_id: org.id,
		user_sub: sub,
		username: users.get(sub)?.username ?? null,
		name: null,
		status: "active",
		role: { slug: m.role },
		roles: [{ slug: m.role }],
		permissions: [],
		custom_attributes: {},
		created_at: 0,
		updated_at: 0,
	});

	const invitationView = (
		org: FakeOrg,
		inv: { id: string; email: string; role: string; state: string },
	) => ({
		object: "invitation",
		id: inv.id,
		organization_id: org.id,
		invited_hint: `${inv.email[0]}***@${inv.email.split("@")[1]}`,
		role_slug: inv.role,
		role_slugs: [inv.role],
		state: inv.state,
		accept_invitation_url: `${FAKE_ISSUER}/invite?id=${inv.id}`,
		expires_at: 0,
		created_at: 0,
		accepted_at: null,
	});

	/** The management API, acting for Bouncer-Act-Sub with Bouncer's org permission checks. */
	const api = async (req: Request, path: string): Promise<Response> => {
		if (req.headers.get("Authorization") !== "Bearer bapp_fake") {
			return json({ error: "unauthorized" }, 401);
		}
		const actSub = req.headers.get("Bouncer-Act-Sub");
		if (actSub !== null && !users.has(actSub)) return json({ error: "invalid_act_sub" }, 403);
		const parts = path.split("/").filter(Boolean); // ["orgs", id?, sub?, subId?]
		// Without Bouncer-Act-Sub the call runs as the app, which may set up organizations for
		// others (domains, auto-join, an admin's email); this fake needs no more of it.
		if (actSub === null) {
			if (parts.length !== 1 || req.method !== "POST") return json({ error: "not_faked" }, 501);
			const body = (await req.json()) as {
				name: string;
				domains?: string[];
				auto_join_domains?: boolean;
				admin_email?: string;
			};
			const org: FakeOrg = {
				id: random("org_").slice(0, 20).replace(/-/g, "x"),
				name: body.name,
				members: new Map(),
				invitations: new Map(),
				domains: body.domains ?? [],
				autoJoinDomains: Boolean(body.auto_join_domains),
				adminEmail: body.admin_email ?? "",
			};
			orgs.set(org.id, org);
			return json(orgView(org), 201);
		}
		const actingUser = users.get(actSub)!;
		if (parts.length === 1 && req.method === "GET") {
			const data = [...orgs.values()]
				.filter((o) => o.members.has(actSub))
				.map((o) => {
					const m = o.members.get(actSub)!;
					return {
						organization: orgView(o),
						membership: {
							object: "organization_membership",
							id: m.id,
							organization_id: o.id,
							status: "active",
							role: { slug: m.role },
							roles: [{ slug: m.role }],
						},
					};
				});
			return json({ object: "list", data });
		}
		if (parts.length === 1 && req.method === "POST") {
			const body = (await req.json()) as {
				name: string;
				domains?: string[];
				auto_join_domains?: boolean;
			};
			// Bouncer: only the app or its admins configure domains and auto-join.
			if ((body.domains?.length || body.auto_join_domains) && !actingUser.appAdmin) {
				return json({ error: "forbidden" }, 403);
			}
			const org: FakeOrg = {
				id: random("org_").slice(0, 20).replace(/-/g, "x"),
				name: body.name,
				members: new Map([[actSub, { id: random("om_"), role: "admin" }]]),
				invitations: new Map(),
				domains: [],
				autoJoinDomains: false,
				adminEmail: "",
			};
			orgs.set(org.id, org);
			return json(orgView(org), 201);
		}
		const org = orgs.get(parts[0] === "orgs" ? (parts[1] ?? "") : "");
		if (!org || !org.members.has(actSub)) return json({ error: "not_found" }, 404);
		const isAdmin = org.members.get(actSub)?.role === "admin";
		const requireAdmin = () =>
			isAdmin ? null : json({ error: "forbidden", error_description: "org admin required" }, 403);
		const [, , collection, itemId] = parts;
		if (collection === "members" && !itemId && req.method === "GET") {
			return json({
				object: "list",
				data: [...org.members].map(([sub, m]) => memberView(org, sub, m)),
			});
		}
		if (collection === "members" && itemId && req.method === "DELETE") {
			const denied = requireAdmin();
			if (denied) return denied;
			for (const [sub, m] of org.members) {
				if (m.id === itemId) org.members.delete(sub);
			}
			return json({ deleted: true });
		}
		if (collection === "invitations" && !itemId && req.method === "GET") {
			const denied = requireAdmin();
			if (denied) return denied;
			return json({
				object: "list",
				data: [...org.invitations.values()].map((i) => invitationView(org, i)),
			});
		}
		if (collection === "invitations" && !itemId && req.method === "POST") {
			const denied = requireAdmin();
			if (denied) return denied;
			const body = (await req.json()) as { email: string; role_slug?: string };
			const inv = {
				id: random("inv_"),
				email: body.email,
				role: body.role_slug ?? "member",
				state: "pending",
			};
			org.invitations.set(inv.id, inv);
			return json(invitationView(org, inv), 201);
		}
		if (collection === "invitations" && itemId && req.method === "DELETE") {
			const denied = requireAdmin();
			if (denied) return denied;
			const inv = org.invitations.get(itemId);
			if (inv) inv.state = "revoked";
			return json({ revoked: true });
		}
		return json({ error: "not_found" }, 404);
	};

	const handle = async (req: Request): Promise<Response> => {
		const url = new URL(req.url);
		calls.push(`${req.method} ${url.pathname}`);
		if (url.pathname === "/.well-known/jwks.json") {
			return json({ keys: [sig.publicJwk, kem] });
		}
		if (url.pathname === "/.well-known/openid-configuration") {
			return json({
				issuer: FAKE_ISSUER,
				authorization_endpoint: `${FAKE_ISSUER}/oauth/authorize`,
				token_endpoint: `${FAKE_ISSUER}/oauth/token`,
				jwks_uri: `${FAKE_ISSUER}/.well-known/jwks.json`,
			});
		}
		if (url.pathname === "/oauth/token" && req.method === "POST") {
			return tokenEndpoint(await formOf(req));
		}
		if (url.pathname === "/oauth/device_authorization" && req.method === "POST") {
			const deviceCode = random("bdc_");
			const userCode = random("").slice(0, 8).toUpperCase();
			devices.set(deviceCode, { userCode, grant: null });
			return json({
				device_code: deviceCode,
				user_code: userCode,
				verification_uri: `${FAKE_ISSUER}/device`,
				verification_uri_complete: `${FAKE_ISSUER}/device?user_code=${userCode}`,
				expires_in: 600,
				interval: 1,
			});
		}
		if (url.pathname === "/oauth/revoke" && req.method === "POST") {
			const token = (await formOf(req)).get("token") ?? "";
			refreshTokens.delete(token);
			return new Response(null, { status: 200 });
		}
		if (url.pathname.startsWith("/api/v1/")) {
			return api(req, url.pathname.slice("/api/v1".length));
		}
		return json({ error: `fake bouncer: unmocked ${req.method} ${url.pathname}` }, 500);
	};

	const realFetch = globalThis.fetch;
	const spy = vi.spyOn(globalThis, "fetch").mockImplementation(async (input, init) => {
		const req = new Request(input, init);
		if (new URL(req.url).origin === FAKE_ISSUER) return handle(req);
		return realFetch(input, init);
	});

	return {
		seed,
		calls,
		addUser(sub, opts = {}) {
			const username = opts.username ?? sub.replace(/^usr_/, "");
			users.set(sub, {
				sub,
				username,
				email: opts.email ?? `${username}@example.test`,
				appAdmin: Boolean(opts.appAdmin),
			});
		},
		addOrg(id, name, members) {
			orgs.set(id, {
				id,
				name,
				members: new Map(
					Object.entries(members).map(([sub, role]) => [sub, { id: `om_${id}_${sub}`, role }]),
				),
				invitations: new Map(),
				domains: [],
				autoJoinDomains: false,
				adminEmail: "",
			});
		},
		approveDevice(userCode, sub, orgId) {
			for (const device of devices.values()) {
				if (device.userCode === userCode) device.grant = { sub, orgId: orgId ?? null };
			}
		},
		issueCode(sub, orgId) {
			const code = random("bac_");
			codes.set(code, { sub, orgId: orgId ?? null });
			return code;
		},
		revoke(sub) {
			revoked.add(sub);
			for (const [token, grant] of refreshTokens) {
				if (grant.sub === sub) refreshTokens.delete(token);
			}
		},
		org(orgId) {
			const o = orgs.get(orgId);
			return (
				o && {
					name: o.name,
					domains: o.domains,
					autoJoinDomains: o.autoJoinDomains,
					adminEmail: o.adminEmail,
				}
			);
		},
		members(orgId) {
			return [...(orgs.get(orgId)?.members ?? [])].map(([sub, m]) => ({ sub, role: m.role }));
		},
		restore() {
			spy.mockRestore();
		},
	};
}
