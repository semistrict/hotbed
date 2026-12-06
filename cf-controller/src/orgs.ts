import { randomHex } from "./ids.ts";

// Organizations as the controller routes them: each organization has its own
// ControllerDO, named from its ID. IDs come from the identity provider
// (Bouncer's org_...), and a legacy ID an organization had before (a WorkOS
// org_..., still embedded in the hbw_/hbj_/hbu_ tokens it minted) is an alias
// of its current one: it keeps reaching the same ControllerDO and is reported
// as the current ID.

export interface OrgEnv {
	/** The organization whose ControllerDO is "default": the cluster's own. */
	DEFAULT_ORG_ID?: string;
	/**
	 * Comma-separated `legacy=current` organization IDs. A legacy ID routes to
	 * the current organization, and the current organization keeps the
	 * ControllerDO the legacy one had.
	 */
	ORG_ID_ALIASES?: string;
}

const ORG_ID_RE = /^[A-Za-z0-9_-]{1,128}$/;

export function isValidOrgId(orgId: string): boolean {
	return ORG_ID_RE.test(orgId);
}

/** env.ORG_ID_ALIASES as a legacy → current map; throws on a malformed entry. */
export function orgIdAliases(env: OrgEnv): Map<string, string> {
	const aliases = new Map<string, string>();
	for (const entry of (env.ORG_ID_ALIASES ?? "").split(",")) {
		const trimmed = entry.trim();
		if (!trimmed) continue;
		const [legacy, current, extra] = trimmed.split("=").map((s) => s.trim());
		if (
			extra !== undefined ||
			!legacy ||
			!current ||
			!isValidOrgId(legacy) ||
			!isValidOrgId(current)
		) {
			throw new Error(`ORG_ID_ALIASES: malformed entry "${trimmed}" (want legacy=current)`);
		}
		aliases.set(legacy, current);
	}
	return aliases;
}

/** The current ID of orgId, which may be a legacy alias. */
export function canonicalOrgId(orgId: string, env: OrgEnv): string {
	const trimmed = orgId.trim();
	return orgIdAliases(env).get(trimmed) ?? trimmed;
}

/** Whether legacy is an alias of current. */
export function isOrgAliasOf(legacy: string, current: string, env: OrgEnv): boolean {
	return Boolean(legacy) && orgIdAliases(env).get(legacy) === current;
}

/** The name of the ControllerDO that holds orgId (current or legacy). */
export function doNameForOrg(orgId: string, env: OrgEnv): string {
	const current = canonicalOrgId(orgId, env);
	if (!current) return "default";
	if (current === (env.DEFAULT_ORG_ID ?? "").trim()) return "default";
	for (const [legacy, target] of orgIdAliases(env)) {
		if (target === current) return `org:${legacy}`;
	}
	return `org:${current}`;
}

// ---- Org-scoped tokens -----------------------------------------------------
// Worker, join and personal API tokens name their organization in clear
// (hbw_<org>.<secret>), so the edge can route them to its ControllerDO
// before that ControllerDO verifies them.

export type OrgTokenKind = "worker" | "join" | "api";

const PREFIX_KIND: Record<string, OrgTokenKind> = { hbw_: "worker", hbj_: "join", hbu_: "api" };

export function formatOrgToken(
	prefix: "hbw" | "hbj" | "hbu",
	orgId: string,
	secret = randomHex(24),
): string {
	const cleanOrg = orgId.trim();
	return cleanOrg ? `${prefix}_${cleanOrg}.${secret}` : `${prefix}_${secret}`;
}

/**
 * The kind and organization an org-scoped token names, or null when token is
 * none. The organization is as written in the token (possibly a legacy alias)
 * and unverified.
 */
export function parseOrgScopedToken(
	token: string,
): { kind: OrgTokenKind; orgId: string | null } | null {
	const kind = PREFIX_KIND[token.slice(0, 4)];
	if (!kind) return null;
	const rest = token.slice(4);
	const dot = rest.indexOf(".");
	if (dot < 0) return { kind, orgId: null };
	const orgId = rest.slice(0, dot);
	const secret = rest.slice(dot + 1);
	if (!orgId || secret.length < 16 || !isValidOrgId(orgId)) return null;
	return { kind, orgId };
}
