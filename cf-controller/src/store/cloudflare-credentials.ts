import { clone } from "@bufbuild/protobuf";
import {
	CloudflareCredentialSchema,
	type CloudflareCredential,
} from "../gen/hotbed/v1/hotbed_pb.ts";
import { str } from "../sql-values.ts";
import { marshal, unmarshal, type SqlKernel } from "./kernel.ts";

export interface CloudflareCredentialSecret {
	token: string;
	refreshToken?: string;
	clientId?: string;
	tokenExpiresAt?: number;
	refreshExpiresAt?: number;
	scopes?: string[];
}

export interface StoredCloudflareCredential {
	cred: CloudflareCredential;
	secret: CloudflareCredentialSecret;
}

function cloneStoredCredential(v: StoredCloudflareCredential): StoredCloudflareCredential {
	return {
		cred: clone(CloudflareCredentialSchema, v.cred),
		secret: {
			...v.secret,
			scopes: v.secret.scopes ? [...v.secret.scopes] : undefined,
		},
	};
}

/** Centralized Cloudflare credentials by name, with write-only secrets. */
export class CloudflareCredentialStore {
	/**
	 * In-memory cache of cloudflare_credentials rows by name. Sole writer in
	 * ControllerDO; caching avoids SQLite reads and secret JSON parsing on every
	 * 5s worker heartbeat.
	 */
	private byNameCache: Map<string, StoredCloudflareCredential> | null = null;

	constructor(private readonly sql: SqlKernel) {
		this.sql.onRollback(() => {
			this.invalidate();
		});
	}

	private invalidate(): void {
		this.byNameCache = null;
	}

	private loadAll(): Map<string, StoredCloudflareCredential> {
		if (this.byNameCache !== null) return this.byNameCache;
		const map = new Map<string, StoredCloudflareCredential>();
		for (const r of this.sql
			.exec("SELECT name, doc, secret FROM cloudflare_credentials ORDER BY name")
			.toArray()) {
			map.set(str(r.name), {
				cred: unmarshal(CloudflareCredentialSchema, str(r.doc)),
				secret: JSON.parse(str(r.secret)) as CloudflareCredentialSecret,
			});
		}
		this.byNameCache = map;
		return map;
	}

	put(cred: CloudflareCredential, secret: CloudflareCredentialSecret): void {
		try {
			this.sql.exec(
				`INSERT INTO cloudflare_credentials (name, doc, secret) VALUES (?, ?, ?)
				 ON CONFLICT (name) DO UPDATE SET doc = excluded.doc, secret = excluded.secret`,
				cred.name,
				marshal(CloudflareCredentialSchema, cred),
				JSON.stringify(secret),
			);
		} finally {
			this.invalidate();
		}
	}

	delete(name: string): boolean {
		try {
			return (
				this.sql.exec("DELETE FROM cloudflare_credentials WHERE name = ?", name).rowsWritten > 0
			);
		} finally {
			this.invalidate();
		}
	}

	list(): CloudflareCredential[] {
		return [...this.loadAll().values()].map((v) => clone(CloudflareCredentialSchema, v.cred));
	}

	get(name: string): StoredCloudflareCredential | null {
		const found = this.loadAll().get(name);
		return found ? cloneStoredCredential(found) : null;
	}

	/**
	 * Resolves the active credential: an explicit name if given, else
	 * "cloudflare" when present, else the first credential alphabetically.
	 */
	resolve(name?: string): StoredCloudflareCredential | null {
		const trimmed = (name ?? "").trim();
		if (trimmed) return this.get(trimmed);
		const all = this.loadAll();
		const preferred = all.get("cloudflare");
		if (preferred) return cloneStoredCredential(preferred);
		const first = all.values().next().value;
		return first ? cloneStoredCredential(first) : null;
	}
}
