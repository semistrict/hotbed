import { clone } from "@bufbuild/protobuf";
import { GitCredentialSchema, type GitCredential } from "../gen/hotbed/v1/hotbed_pb.ts";
import { str } from "../sql-values.ts";
import { marshal, unmarshal, type SqlKernel } from "./kernel.ts";

export interface GitCredentialSecret {
	token: string;
	refreshToken?: string;
	clientId?: string;
	tokenExpiresAt?: number;
	refreshExpiresAt?: number;
}

export interface StoredGitCredential {
	cred: GitCredential;
	secret: GitCredentialSecret;
}

function cloneStored(entry: StoredGitCredential): StoredGitCredential {
	return {
		cred: clone(GitCredentialSchema, entry.cred),
		secret: { ...entry.secret },
	};
}

/** Git credentials by name, with their secrets, served to workers by host. */
export class GitCredentialStore {
	private cache: StoredGitCredential[] | null = null;

	constructor(private readonly sql: SqlKernel) {
		this.sql.onRollback(() => {
			this.cache = null;
		});
	}

	private loadAll(): StoredGitCredential[] {
		if (this.cache !== null) return this.cache;
		this.cache = this.sql
			.exec("SELECT doc, secret FROM git_credentials ORDER BY name")
			.toArray()
			.map((r) => ({
				cred: unmarshal(GitCredentialSchema, str(r.doc)),
				secret: JSON.parse(str(r.secret)) as GitCredentialSecret,
			}));
		return this.cache;
	}

	put(cred: GitCredential, secret: GitCredentialSecret): void {
		this.sql.exec(
			`INSERT INTO git_credentials (name, host, doc, secret) VALUES (?, ?, ?, ?)
			 ON CONFLICT (name) DO UPDATE SET host = excluded.host, doc = excluded.doc, secret = excluded.secret`,
			cred.name,
			cred.host,
			marshal(GitCredentialSchema, cred),
			JSON.stringify(secret),
		);
		this.cache = null;
	}

	delete(name: string): boolean {
		const deleted =
			this.sql.exec("DELETE FROM git_credentials WHERE name = ?", name).rowsWritten > 0;
		if (deleted) this.cache = null;
		return deleted;
	}

	list(): GitCredential[] {
		return this.loadAll().map((e) => clone(GitCredentialSchema, e.cred));
	}

	byHost(host: string): StoredGitCredential[] {
		return this.loadAll()
			.filter((e) => e.cred.host === host)
			.map(cloneStored);
	}
}
