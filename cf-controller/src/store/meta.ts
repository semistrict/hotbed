import { eq } from "drizzle-orm";
import * as dbSchema from "../db/schema.ts";
import { str } from "../sql-values.ts";
import type { SqlKernel } from "./kernel.ts";

/**
 * Ephemeral CLI auth handoff / device-flow keys are unbounded and pruned on a
 * timer; keep them out of the long-lived in-memory cache.
 */
function isCacheableMetaKey(key: string): boolean {
	return !(
		key.startsWith("sandbox:") ||
		key.startsWith("sandbox-exp:") ||
		key.startsWith("sandbox-grant:") ||
		key.startsWith("cli_handoff:") ||
		key.startsWith("cli_device:") ||
		key.startsWith("cli_device_code:")
	);
}

/** kv_meta: the controller's own settings and one-off markers, by key. */
export class MetaStore {
	private nextSandboxExpiry = 0;
	private readonly cache = new Map<string, string | null>();

	constructor(private readonly sql: SqlKernel) {
		this.sql.onRollback(() => {
			this.cache.clear();
			this.nextSandboxExpiry = 0;
		});
	}

	// Seek only due leases. Old expiry entries cannot erase a renewed placement.
	pruneSandboxes(now: number): void {
		if (now < this.nextSandboxExpiry) return;
		const due = Array.from(
			this.sql.exec<{ key: string; value: string }>(
				"SELECT key,value FROM kv_meta WHERE key >= 'sandbox-exp:' AND key < ? ORDER BY key LIMIT 128",
				"sandbox-exp:" + (now + 1) + ":",
			),
		);
		for (const row of due) {
			const current = this.get(row.value);
			if (current && JSON.parse(current).expiresAt <= now) this.delete(row.value);
			this.delete(row.key);
		}
		const [next] = this.sql.exec<{ key: string }>(
			"SELECT key FROM kv_meta WHERE key >= 'sandbox-exp:' AND key < 'sandbox-exp;' ORDER BY key LIMIT 1",
		);
		this.nextSandboxExpiry = next ? Number(next.key.split(":")[1]) : Infinity;
	}
	get(key: string): string | null {
		if (isCacheableMetaKey(key)) {
			const cached = this.cache.get(key);
			if (cached !== undefined) return cached;
		}
		const row = this.sql.db
			.select({ value: dbSchema.kvMeta.value })
			.from(dbSchema.kvMeta)
			.where(eq(dbSchema.kvMeta.key, key))
			.get();
		const value = row?.value ?? null;
		if (isCacheableMetaKey(key)) {
			this.cache.set(key, value);
		}
		return value;
	}

	set(key: string, value: string): void {
		if (key.startsWith("sandbox-exp:"))
			this.nextSandboxExpiry = Math.min(this.nextSandboxExpiry, Number(key.split(":")[1]));
		try {
			this.sql.db
				.insert(dbSchema.kvMeta)
				.values({ key, value })
				.onConflictDoUpdate({ target: dbSchema.kvMeta.key, set: { value } })
				.run();
			if (isCacheableMetaKey(key)) {
				this.cache.set(key, value);
			}
		} catch (err) {
			this.cache.delete(key);
			throw err;
		}
	}

	delete(key: string): void {
		try {
			this.sql.db.delete(dbSchema.kvMeta).where(eq(dbSchema.kvMeta.key, key)).run();
			if (isCacheableMetaKey(key)) {
				this.cache.set(key, null);
			}
		} catch (err) {
			this.cache.delete(key);
			throw err;
		}
	}

	/** Lists every key starting with `prefix` (must end with `:` so ASCII range seeks the PK B-tree). */
	listPrefix(prefix: string): Array<{ key: string; value: string }> {
		if (!prefix.endsWith(":")) {
			throw new Error(`listPrefix requires a ':'-terminated prefix, got ${JSON.stringify(prefix)}`);
		}
		const upper = `${prefix.slice(0, -1)};`;
		const out: Array<{ key: string; value: string }> = [];
		for (const r of this.sql.exec(
			"SELECT key, value FROM kv_meta WHERE key >= ? AND key < ?",
			prefix,
			upper,
		)) {
			out.push({ key: str(r.key), value: str(r.value) });
		}
		return out;
	}

	/** Deletes every key starting with `prefix` (must end with `:` so ASCII range seeks the PK B-tree). */
	deletePrefix(prefix: string): number {
		if (!prefix.endsWith(":")) {
			throw new Error(
				`deletePrefix requires a ':'-terminated prefix, got ${JSON.stringify(prefix)}`,
			);
		}
		const upper = `${prefix.slice(0, -1)};`;
		try {
			const res = this.sql.exec("DELETE FROM kv_meta WHERE key >= ? AND key < ?", prefix, upper);
			for (const key of this.cache.keys()) {
				if (key.startsWith(prefix)) {
					this.cache.set(key, null);
				}
			}
			return res.rowsWritten;
		} catch (err) {
			for (const key of this.cache.keys()) {
				if (key.startsWith(prefix)) {
					this.cache.delete(key);
				}
			}
			throw err;
		}
	}

	prune(nowMs: number): void {
		// Use exact ASCII range bounds (`:` = 0x3a, `;` = 0x3b) instead of LIKE so
		// SQLite seeks kv_meta's primary key B-tree rather than scanning the table.
		this.sql.exec(
			"DELETE FROM kv_meta WHERE key >= 'cli_handoff:' AND key < 'cli_handoff;' AND CAST(value AS INTEGER) < ?",
			nowMs,
		);
		const rows = this.sql.exec<{ key: string; value: string }>(
			"SELECT key, value FROM kv_meta WHERE key >= 'cli_device:' AND key < 'cli_device;'",
		);
		for (const row of rows) {
			try {
				const parsed = JSON.parse(row.value) as { exp?: number; userCode?: string };
				if (typeof parsed.exp !== "number" || parsed.exp < nowMs) {
					this.delete(row.key);
					if (parsed.userCode) {
						this.delete(`cli_device_code:${parsed.userCode}`);
					}
				}
			} catch {
				this.delete(row.key);
			}
		}
	}
}
