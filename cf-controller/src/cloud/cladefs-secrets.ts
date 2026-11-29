// The cluster's cladefs secrets (the cloud secrets cladefsd-env and
// cladefs-master-key) are what every node's cladefs daemon runs with, so
// every node's cells are in one bucket. A worker reports what its daemon runs
// with (HeartbeatRequest.cladefs_store); the controller places no work on a
// node whose daemon runs with others (cladefsStoreMismatch). The digest is
// internal/cladefsconf's Digest, computed alike here: the two must agree, or
// every node is refused (test/cladefs-secrets.test.ts and the Go test share a
// vector).

import { create } from "@bufbuild/protobuf";

import { sha256Hex } from "../auth.ts";
import { type CladefsStore, CladefsStoreSchema } from "../gen/hotbed/v1/hotbed_pb.ts";

/** An environment file's variables, in order. */
export type EnvVars = [key: string, value: string][];

/**
 * parseEnv reads a systemd environment file, as cladefsd's is
 * (EnvironmentFile=): KEY=VALUE lines, a value in quotes or not, and
 * comments. It throws on a line that is none of them.
 */
export function parseEnv(text: string): EnvVars {
	const out: EnvVars = [];
	const lines = text.split("\n");
	for (let i = 0; i < lines.length; i++) {
		const line = lines[i].trim();
		if (!line || line.startsWith("#") || line.startsWith(";")) continue;
		const eq = line.indexOf("=");
		const key = eq < 0 ? "" : line.slice(0, eq).trim();
		if (!key || /[ \t]/.test(key)) {
			throw new Error(`line ${i + 1} is no KEY=VALUE`);
		}
		let value = line.slice(eq + 1).trim();
		if (
			value.length >= 2 &&
			(value[0] === '"' || value[0] === "'") &&
			value[value.length - 1] === value[0]
		) {
			value = value.slice(1, -1);
		}
		out.push([key, value]);
	}
	return out;
}

/** envGet is key's last value in env, as systemd reads it; "" if none. */
export function envGet(env: EnvVars, key: string): string {
	for (let i = env.length - 1; i >= 0; i--) {
		if (env[i][0] === key) return env[i][1];
	}
	return "";
}

/**
 * secretKey says whether an environment file's key is one of the cluster's
 * secrets (internal/cladefsconf's SecretKey): CLADEFSD_BUCKET,
 * CLADEFSD_TOKEN and AWS_*. A host's file may set others of its own.
 */
export function secretKey(key: string): boolean {
	return key === "CLADEFSD_BUCKET" || key === "CLADEFSD_TOKEN" || key.startsWith("AWS_");
}

/**
 * secretsDigest is the hex SHA-256 of what env's secrets and masterKey say:
 * each secret's last value, KEY=VALUE\n in key order, a NUL, and the
 * master key's bytes.
 */
export async function secretsDigest(env: EnvVars, masterKey: string): Promise<string> {
	const last = new Map<string, string>();
	for (const [k, v] of env) if (secretKey(k)) last.set(k, v);
	const keys = [...last.keys()].sort((a, b) => (a < b ? -1 : a > b ? 1 : 0));
	const text = keys.map((k) => `${k}=${last.get(k)}\n`).join("");
	return sha256Hex(`${text}\0${masterKey}`);
}

/**
 * describeSecrets is the store the cluster's secrets name: their bucket,
 * endpoint and digest.
 */
export async function describeSecrets(envText: string, masterKey: string): Promise<CladefsStore> {
	const env = parseEnv(envText);
	return create(CladefsStoreSchema, {
		bucket: envGet(env, "CLADEFSD_BUCKET"),
		endpoint: envGet(env, "AWS_ENDPOINT"),
		secretsDigest: await secretsDigest(env, masterKey),
	});
}

/**
 * cladefsStoreMismatch is how a node's reported store differs from the
 * cluster's, "" when it does not: a node whose daemon is on another bucket,
 * or runs with other secrets, gets no work. A node that cannot say its
 * digest but is on the cluster's bucket (a Mac whose daemon predates the
 * report) is the cluster's: its error says what it cannot tell.
 */
export function cladefsStoreMismatch(node: CladefsStore, cluster: CladefsStore): string {
	if (!node.bucket) {
		return `its cladefs daemon's bucket is unknown${node.error ? `: ${node.error}` : ""}`;
	}
	if (node.bucket !== cluster.bucket) {
		return `its cladefs daemon keeps its cells in ${node.bucket}, not the cluster's ${cluster.bucket}`;
	}
	if (node.endpoint && node.endpoint !== cluster.endpoint) {
		return `its cladefs daemon's bucket ${node.bucket} is at ${node.endpoint}, not the cluster's ${cluster.endpoint}`;
	}
	if (node.secretsDigest && node.secretsDigest !== cluster.secretsDigest) {
		return "its cladefs daemon runs with other credentials or master key than the cluster's (cladefsd-env, cladefs-master-key)";
	}
	return "";
}
