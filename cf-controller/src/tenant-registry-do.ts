import { DurableObject } from "cloudflare:workers";
import { firstRow, num, str } from "./sql-values.ts";

export interface TenantAssignment {
	orgKey: string;
	tenantId: string;
	createdAt: number;
}

/**
 * Single global SQLite Durable Object ("global") that assigns each Hotbed
 * organization a permanent, unique cladefs uint64 tenant ID.
 *
 * Tenant `0` is reserved for the existing/default organization so legacy R2
 * cells, shared bases, and live workspaces continue without data loss. All
 * other organizations receive monotonically allocated positive IDs (1, 2, ...).
 */
export class TenantRegistryDO extends DurableObject<Env> {
	private sql: SqlStorage;

	constructor(ctx: DurableObjectState, env: Env) {
		super(ctx, env);
		this.sql = ctx.storage.sql;
		void this.ctx.blockConcurrencyWhile(async () => {
			this.sql.exec(`
				CREATE TABLE IF NOT EXISTS org_tenants (
					org_key TEXT PRIMARY KEY,
					tenant_id INTEGER NOT NULL UNIQUE,
					created_at INTEGER NOT NULL
				);
				CREATE TABLE IF NOT EXISTS registry_meta (
					key TEXT PRIMARY KEY,
					value TEXT NOT NULL
				);
			`);
		});
	}

	assignTenant(orgKeyRaw: string, opts?: { isDefault?: boolean }): string {
		const orgKey = orgKeyRaw.trim();
		if (!orgKey) {
			throw new Error("orgKey is required");
		}
		const isDefault = Boolean(opts?.isDefault);
		return this.ctx.storage.transactionSync(() => {
			const existing = firstRow(
				this.sql,
				"SELECT tenant_id FROM org_tenants WHERE org_key = ?",
				orgKey,
			);
			if (existing) {
				return String(num(existing.tenant_id));
			}

			const nowMs = Date.now();
			if (isDefault) {
				const zeroHolder = firstRow(
					this.sql,
					"SELECT org_key FROM org_tenants WHERE tenant_id = 0",
				);
				if (!zeroHolder) {
					this.sql.exec(
						"INSERT INTO org_tenants (org_key, tenant_id, created_at) VALUES (?, 0, ?)",
						orgKey,
						nowMs,
					);
					return "0";
				}
				const holderKey = str(zeroHolder.org_key);
				if (holderKey === "default" && orgKey !== "default") {
					this.sql.exec(
						"UPDATE org_tenants SET org_key = ? WHERE org_key = 'default' AND tenant_id = 0",
						orgKey,
					);
					return "0";
				}
				// Another real organization already permanently owns tenant 0; fall
				// through to allocate a unique positive tenant ID so orgs never collide.
			}

			const metaRow = firstRow(
				this.sql,
				"SELECT value FROM registry_meta WHERE key = 'next_tenant_id'",
			);
			const metaNext = metaRow ? num(metaRow.value) : 1;
			const maxRow = firstRow(
				this.sql,
				"SELECT COALESCE(MAX(tenant_id), 0) AS max_id FROM org_tenants",
			);
			const maxId = maxRow ? num(maxRow.max_id) : 0;
			const assigned = Math.max(1, Number.isFinite(metaNext) ? metaNext : 1, maxId + 1);

			this.sql.exec(
				"INSERT INTO org_tenants (org_key, tenant_id, created_at) VALUES (?, ?, ?)",
				orgKey,
				assigned,
				nowMs,
			);
			this.sql.exec(
				`INSERT INTO registry_meta (key, value) VALUES ('next_tenant_id', ?)
				 ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
				String(assigned + 1),
			);
			return String(assigned);
		});
	}

	getTenant(orgKeyRaw: string): string | null {
		const orgKey = orgKeyRaw.trim();
		if (!orgKey) return null;
		const row = firstRow(this.sql, "SELECT tenant_id FROM org_tenants WHERE org_key = ?", orgKey);
		if (!row) return null;
		return String(num(row.tenant_id));
	}

	listTenants(): TenantAssignment[] {
		const out: TenantAssignment[] = [];
		for (const r of this.sql.exec(
			"SELECT org_key, tenant_id, created_at FROM org_tenants ORDER BY tenant_id ASC",
		)) {
			out.push({
				orgKey: str(r.org_key),
				tenantId: String(num(r.tenant_id)),
				createdAt: num(r.created_at),
			});
		}
		return out;
	}
}
