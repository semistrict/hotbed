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

/** Centralized Cloudflare credentials by name, with write-only secrets. */
export class CloudflareCredentialStore {
	constructor(private readonly sql: SqlKernel) {}

	put(cred: CloudflareCredential, secret: CloudflareCredentialSecret): void {
		this.sql.exec(
			`INSERT INTO cloudflare_credentials (name, doc, secret) VALUES (?, ?, ?)
			 ON CONFLICT (name) DO UPDATE SET doc = excluded.doc, secret = excluded.secret`,
			cred.name,
			marshal(CloudflareCredentialSchema, cred),
			JSON.stringify(secret),
		);
	}

	delete(name: string): boolean {
		return this.sql.exec("DELETE FROM cloudflare_credentials WHERE name = ?", name).rowsWritten > 0;
	}

	list(): CloudflareCredential[] {
		return this.sql
			.exec("SELECT doc FROM cloudflare_credentials ORDER BY name")
			.toArray()
			.map((r) => unmarshal(CloudflareCredentialSchema, str(r.doc)));
	}

	get(name: string): StoredCloudflareCredential | null {
		const rows = this.sql
			.exec("SELECT doc, secret FROM cloudflare_credentials WHERE name = ?", name)
			.toArray();
		if (rows.length === 0) return null;
		return {
			cred: unmarshal(CloudflareCredentialSchema, str(rows[0].doc)),
			secret: JSON.parse(str(rows[0].secret)) as CloudflareCredentialSecret,
		};
	}

	/**
	 * Resolves the active credential: an explicit name if given, else
	 * "cloudflare" when present, else the first credential alphabetically.
	 */
	resolve(name?: string): StoredCloudflareCredential | null {
		const trimmed = (name ?? "").trim();
		if (trimmed) return this.get(trimmed);
		const preferred = this.get("cloudflare");
		if (preferred) return preferred;
		const rows = this.sql
			.exec("SELECT doc, secret FROM cloudflare_credentials ORDER BY name LIMIT 1")
			.toArray();
		if (rows.length === 0) return null;
		return {
			cred: unmarshal(CloudflareCredentialSchema, str(rows[0].doc)),
			secret: JSON.parse(str(rows[0].secret)) as CloudflareCredentialSecret,
		};
	}
}
