import { create } from "@bufbuild/protobuf";
import { describe, expect, it } from "vitest";
import { CladefsStoreSchema } from "../src/gen/hotbed/v1/hotbed_pb.ts";
import {
	cladefsStoreMismatch,
	describeSecrets,
	envGet,
	parseEnv,
} from "../src/cloud/cladefs-secrets.ts";

// The vector internal/cladefsconf's test digests too: a node and the
// controller must agree on it, or every node is refused.
const vectorEnv =
	'# the bucket\nCLADEFSD_BUCKET=s3://old\nCLADEFSD_TOKEN=7\nAWS_ENDPOINT="https://acct.r2.example"\nAWS_SECRET_ACCESS_KEY=s3cr=t\nCLADEFSD_BUCKET=s3://cells\n';
const vectorKey = "master-key-bytes\n";
const digestVector = "819dc4eb20af9401e7aea63d472a4fbfee4223ea595a5f11f04687558a414025";

describe("describeSecrets", () => {
	it("digests what the secrets say as a node's worker does", async () => {
		const got = await describeSecrets(vectorEnv, vectorKey);
		expect(got.bucket).toBe("s3://cells");
		expect(got.endpoint).toBe("https://acct.r2.example");
		expect(got.secretsDigest).toBe(digestVector);
		const same =
			"AWS_SECRET_ACCESS_KEY=s3cr=t\nAWS_ENDPOINT=https://acct.r2.example\nCLADEFSD_TOKEN=7\nCLADEFSD_BUCKET=s3://cells";
		expect((await describeSecrets(same, vectorKey)).secretsDigest).toBe(digestVector);
		expect(
			(await describeSecrets(`${same}\nCLADEFSD_PEER_ADDRESS=10.0.0.1:9185`, vectorKey))
				.secretsDigest,
		).toBe(digestVector);
		expect((await describeSecrets(same, "master-key-bytes")).secretsDigest).not.toBe(digestVector);
	});

	it("reads systemd's environment files", () => {
		const env = parseEnv("# c\n\nA=1\n B = 'two words' \n;x\nC=\"q\"\nD=\nA=2\n");
		expect(env).toEqual([
			["A", "1"],
			["B", "two words"],
			["C", "q"],
			["D", ""],
			["A", "2"],
		]);
		expect(envGet(env, "A")).toBe("2");
		expect(() => parseEnv("A=1\nnot a variable\n")).toThrow("line 2 is no KEY=VALUE");
	});
});

describe("cladefsStoreMismatch", () => {
	const cluster = create(CladefsStoreSchema, {
		bucket: "s3://cells",
		endpoint: "https://acct.r2.example",
		secretsDigest: digestVector,
	});
	const node = (o: Partial<typeof cluster>) => create(CladefsStoreSchema, { ...cluster, ...o });

	it("is nothing for a node on the cluster's secrets", () => {
		expect(cladefsStoreMismatch(node({}), cluster)).toBe("");
	});

	it("names another bucket, endpoint, or secrets", () => {
		expect(cladefsStoreMismatch(node({ bucket: "file:///private" }), cluster)).toBe(
			"its cladefs daemon keeps its cells in file:///private, not the cluster's s3://cells",
		);
		expect(cladefsStoreMismatch(node({ endpoint: "https://other.r2.example" }), cluster)).toBe(
			"its cladefs daemon's bucket s3://cells is at https://other.r2.example, not the cluster's https://acct.r2.example",
		);
		expect(cladefsStoreMismatch(node({ secretsDigest: "00" }), cluster)).toBe(
			"its cladefs daemon runs with other credentials or master key than the cluster's (cladefsd-env, cladefs-master-key)",
		);
		expect(
			cladefsStoreMismatch(
				node({ bucket: "", error: "read /etc/cladefs/cladefsd.env: denied" }),
				cluster,
			),
		).toBe("its cladefs daemon's bucket is unknown: read /etc/cladefs/cladefsd.env: denied");
	});

	it("takes a node on the cluster's bucket that cannot say its digest", () => {
		expect(
			cladefsStoreMismatch(
				node({ secretsDigest: "", endpoint: "", error: "an older daemon" }),
				cluster,
			),
		).toBe("");
	});
});
