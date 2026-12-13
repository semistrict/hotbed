import { env, SELF } from "cloudflare:test";
import { createClient, type Interceptor } from "@connectrpc/connect";
import { createFetchClient } from "@connectrpc/connect/protocol";
import { createTransport } from "@connectrpc/connect/protocol-connect";
import { describe, expect, it } from "vite-plus/test";
import {
	matchesGitHubRefPatterns,
	mintGitHubAppJWT,
	parseGitHubOwnerRepo,
	reportGitHubCommitStatus,
	signGitHubWebhookBody,
	upsertGitHubCheckRun,
	verifyGitHubWebhookSignature,
} from "../src/ci-github.ts";
import { CIService, ClusterService } from "../src/gen/hotbed/v1/hotbed_pb.ts";
import type { ControllerEnv } from "../src/controller-do.ts";

const OWNER_TOKEN = "test-owner-secret";

function makeClients() {
	const authInterceptor: Interceptor = (next) => async (req) => {
		req.header.set("Authorization", `Bearer ${OWNER_TOKEN}`);
		req.header.set("X-Hotbed-Host", "macbook");
		return next(req);
	};
	const transport = createTransport({
		httpClient: createFetchClient((input, init) => SELF.fetch(input, init)),
		baseUrl: "https://controller.test",
		useBinaryFormat: true,
		interceptors: [authInterceptor],
		sendCompression: null,
		acceptCompression: [],
		compressMinBytes: 0,
		readMaxBytes: 0xffffffff,
		writeMaxBytes: 0xffffffff,
	});
	return {
		cluster: createClient(ClusterService, transport),
		ci: createClient(CIService, transport),
	};
}

function bytesToPem(der: Uint8Array, label: string): string {
	let bin = "";
	for (let i = 0; i < der.byteLength; i++) bin += String.fromCharCode(der[i]);
	const b64 = btoa(bin).replace(/(.{64})/g, "$1\n");
	return `-----BEGIN ${label}-----\n${b64}\n-----END ${label}-----`;
}

/** Extracts the inner PKCS#1 RSAPrivateKey DER bytes from a PKCS#8 PrivateKeyInfo DER sequence. */
function unwrapPkcs8ToPkcs1(pkcs8: Uint8Array): Uint8Array {
	const readLen = (buf: Uint8Array, off: number): { len: number; next: number } => {
		const b = buf[off];
		if (b < 0x80) return { len: b, next: off + 1 };
		const n = b & 0x7f;
		let len = 0;
		for (let i = 0; i < n; i++) len = (len << 8) | buf[off + 1 + i];
		return { len, next: off + 1 + n };
	};
	// Outer SEQUENCE
	let off = readLen(pkcs8, 1).next;
	// Version INTEGER
	const v = readLen(pkcs8, off + 1);
	off = v.next + v.len;
	// AlgorithmIdentifier SEQUENCE
	const alg = readLen(pkcs8, off + 1);
	off = alg.next + alg.len;
	// PrivateKey OCTET STRING (tag 0x04)
	if (pkcs8[off] !== 0x04) throw new Error("expected OCTET STRING in PKCS#8");
	const oct = readLen(pkcs8, off + 1);
	return pkcs8.subarray(oct.next, oct.next + oct.len);
}

describe("ci-github helpers", () => {
	it("verifies HMAC-SHA256 webhook signatures and rejects tampered payloads", async () => {
		const secret = "whsec_super_secret_key_1234";
		const body = JSON.stringify({ zen: "Keep it logically awesome." });
		const sig = await signGitHubWebhookBody(secret, body);
		expect(sig).toMatch(/^sha256=[0-9a-f]{64}$/);
		expect(await verifyGitHubWebhookSignature(secret, body, sig)).toBe(true);
		expect(await verifyGitHubWebhookSignature(secret, `${body} `, sig)).toBe(false);
		expect(await verifyGitHubWebhookSignature("wrong_secret_1234", body, sig)).toBe(false);
		expect(await verifyGitHubWebhookSignature(secret, body, "sha1=deadbeef")).toBe(false);
	});

	it("matches GitHub Actions branch and tag glob patterns including negation", () => {
		expect(matchesGitHubRefPatterns("main", ["main"])).toBe(true);
		expect(matchesGitHubRefPatterns("dev", ["main"])).toBe(false);
		expect(matchesGitHubRefPatterns("feature/nested/branch", ["*"])).toBe(true);
		expect(matchesGitHubRefPatterns("release/v1", ["release/*"])).toBe(true);
		expect(matchesGitHubRefPatterns("release/v1/sub", ["release/*"])).toBe(false);
		expect(matchesGitHubRefPatterns("release/v1/sub", ["release/**"])).toBe(true);
		expect(matchesGitHubRefPatterns("release/v1", ["release/**", "!release/v1"])).toBe(false);
		expect(matchesGitHubRefPatterns("v1.2.3", ["v*"])).toBe(true);
	});

	it("normalizes GitHub repository strings across shorthand, HTTPS, and SSH URLs", () => {
		expect(parseGitHubOwnerRepo("acme/app")).toEqual({
			host: "github.com",
			owner: "acme",
			repo: "app",
			fullName: "acme/app",
		});
		expect(parseGitHubOwnerRepo("https://github.com/acme/app.git")).toEqual({
			host: "github.com",
			owner: "acme",
			repo: "app",
			fullName: "acme/app",
		});
		expect(parseGitHubOwnerRepo("git@ghe.example.com:acme/app.git")).toEqual({
			host: "ghe.example.com",
			owner: "acme",
			repo: "app",
			fullName: "acme/app",
		});
		expect(parseGitHubOwnerRepo("github.com/acme/app")).toEqual({
			host: "github.com",
			owner: "acme",
			repo: "app",
			fullName: "acme/app",
		});
		expect(parseGitHubOwnerRepo("not-a-repo")).toBeNull();
	});

	it("mints valid RS256 GitHub App JWTs from both PKCS#8 and PKCS#1 PEM keys", async () => {
		const kp = (await crypto.subtle.generateKey(
			{
				name: "RSASSA-PKCS1-v1_5",
				modulusLength: 2048,
				publicExponent: new Uint8Array([1, 0, 1]),
				hash: "SHA-256",
			},
			true,
			["sign", "verify"],
		)) as CryptoKeyPair;
		const pkcs8Buf = (await crypto.subtle.exportKey("pkcs8", kp.privateKey)) as ArrayBuffer;
		const pkcs8 = new Uint8Array(pkcs8Buf);
		const pkcs1 = unwrapPkcs8ToPkcs1(pkcs8);

		for (const pem of [bytesToPem(pkcs8, "PRIVATE KEY"), bytesToPem(pkcs1, "RSA PRIVATE KEY")]) {
			const jwt = await mintGitHubAppJWT("12345", pem, 1_700_000_000);
			const parts = jwt.split(".");
			expect(parts).toHaveLength(3);
			const payload = JSON.parse(atob(parts[1].replace(/-/g, "+").replace(/_/g, "/"))) as {
				iss: string;
				iat: number;
				exp: number;
			};
			expect(payload.iss).toBe("12345");
			expect(payload.iat).toBe(1_700_000_000 - 60);
			expect(payload.exp).toBe(1_700_000_000 + 540);
			const sigBin = atob(parts[2].replace(/-/g, "+").replace(/_/g, "/"));
			const sigBytes = new Uint8Array(sigBin.length);
			for (let i = 0; i < sigBin.length; i++) sigBytes[i] = sigBin.charCodeAt(i);
			const ok = await crypto.subtle.verify(
				"RSASSA-PKCS1-v1_5",
				kp.publicKey,
				sigBytes,
				new TextEncoder().encode(`${parts[0]}.${parts[1]}`),
			);
			expect(ok).toBe(true);
		}
	});

	it("formats Commit Status and Check Run payloads including inline annotations", async () => {
		const calls: Array<{ url: string; method: string; body: Record<string, unknown> }> = [];
		const fakeFetch: typeof fetch = async (input, init) => {
			const url =
				typeof input === "string" ? input : input instanceof URL ? input.toString() : input.url;
			const rawBody = typeof init?.body === "string" ? init.body : "{}";
			calls.push({
				url,
				method: init?.method ?? "GET",
				body: JSON.parse(rawBody) as Record<string, unknown>,
			});
			return Response.json({ id: 987654 }, { status: 201 });
		};

		await reportGitHubCommitStatus({
			apiBase: "https://api.github.com",
			token: "gho_test",
			owner: "acme",
			repo: "app",
			sha: "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef",
			state: "success",
			context: "hotbed / CI / test",
			description: "Passed in 12s",
			targetUrl: "https://hotbed.example/ci/ci-1234",
			fetcher: fakeFetch,
		});
		expect(calls[0].url).toBe(
			"https://api.github.com/repos/acme/app/statuses/deadbeefdeadbeefdeadbeefdeadbeefdeadbeef",
		);
		expect(calls[0].body).toMatchObject({
			state: "success",
			context: "hotbed / CI / test",
			description: "Passed in 12s",
			target_url: "https://hotbed.example/ci/ci-1234",
		});

		const id = await upsertGitHubCheckRun({
			apiBase: "https://api.github.com",
			token: "ghs_app",
			owner: "acme",
			repo: "app",
			name: "CI / test",
			headSha: "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef",
			externalId: "ci-1234/test",
			detailsUrl: "https://hotbed.example/ci/ci-1234",
			status: "completed",
			conclusion: "failure",
			title: "Failed in 8s",
			summary: "Unit tests failed",
			annotations: [
				{ level: "error", file: "src/main.go", line: 42, title: "TestFail", message: "boom" },
			],
			fetcher: fakeFetch,
		});
		expect(id).toBe("987654");
		expect(calls[1].method).toBe("POST");
		expect(calls[1].body).toMatchObject({
			name: "CI / test",
			status: "completed",
			conclusion: "failure",
			external_id: "ci-1234/test",
			output: {
				title: "Failed in 8s",
				annotations: [
					{
						path: "src/main.go",
						start_line: 42,
						end_line: 42,
						annotation_level: "failure",
						title: "TestFail",
						message: "boom",
					},
				],
			},
		});

		const updatedId = await upsertGitHubCheckRun({
			apiBase: "https://api.github.com",
			token: "ghs_app",
			owner: "acme",
			repo: "app",
			checkRunId: id,
			name: "CI / test",
			headSha: "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef",
			externalId: "ci-1234/test",
			status: "in_progress",
			title: "Running on ubu1",
			summary: "Running",
			fetcher: fakeFetch,
		});
		expect(updatedId).toBe("987654");
		expect(calls[2].method).toBe("PATCH");
		expect(calls[2].url).toBe("https://api.github.com/repos/acme/app/check-runs/987654");
	});
});

describe("GitHub CI webhook controller flow", () => {
	async function postWebhook(
		webhookUrl: string,
		secret: string,
		event: string,
		deliveryId: string,
		payload: unknown,
		sigOverride?: string,
	): Promise<Response> {
		const raw = JSON.stringify(payload);
		const sig = sigOverride ?? (await signGitHubWebhookBody(secret, raw));
		return SELF.fetch(webhookUrl, {
			method: "POST",
			headers: {
				"Content-Type": "application/json",
				"X-GitHub-Event": event,
				"X-GitHub-Delivery": deliveryId,
				"X-Hub-Signature-256": sig,
			},
			body: raw,
		});
	}

	it("handles CRUD, HMAC verification, push globs, PR open/sync/fork gating, check_run rerun, and SQL table denial", async () => {
		const { cluster, ci } = makeClients();
		const proj = `whproj-${crypto.randomUUID().slice(0, 8)}`;
		await cluster.addProject({
			name: proj,
			repos: ["https://github.com/acme/widgets.git"],
		});

		await ci.registerCIWorkflow({
			name: "pr-and-push",
			project: proj,
			workflowFile: ".github/workflows/ci.yml",
			workflowYaml: `
name: Widgets CI
on:
  push:
    branches: [main, "release/*"]
    tags: ["v*"]
  pull_request:
    branches: [main]
jobs:
  test:
    runs-on: ubuntu-latest
    steps:
      - run: echo ok
`,
		});

		// Create webhook (report_mode=none so test doesn't make outbound HTTP calls to api.github.com).
		const created = await ci.createCIWebhook({
			project: proj,
			reportMode: "none",
		});
		expect(created.webhook?.id).toMatch(/^ghw_/);
		expect(created.webhook?.githubRepo).toBe("acme/widgets");
		expect(created.webhook?.webhookUrl).toContain(
			`/webhooks/github/default/${created.webhook?.id}`,
		);
		expect(created.secret).toMatch(/^whsec_/);

		const wh = created.webhook!;
		const secret = created.secret;

		// Admin Explorer SQL must deny reading ci_github_webhooks (contains plaintext secret / private key).
		const stub = (env as unknown as ControllerEnv).CONTROLLER.getByName("default");
		const denied = await stub.adminQuerySql("SELECT * FROM ci_github_webhooks");
		expect(denied.ok).toBe(false);

		// Invalid signature -> 401; unknown webhook -> 404.
		const badSig = await postWebhook(
			wh.webhookUrl,
			secret,
			"ping",
			"deliv-bad",
			{ zen: "nope" },
			"sha256=" + "0".repeat(64),
		);
		expect(badSig.status).toBe(401);

		const notFound = await postWebhook(
			"https://controller.test/webhooks/github/default/ghw_doesnotexist",
			secret,
			"ping",
			"deliv-404",
			{ zen: "nope" },
		);
		expect(notFound.status).toBe(404);

		// Ping succeeds.
		const pingRes = await postWebhook(wh.webhookUrl, secret, "ping", "deliv-ping", {
			zen: "Design for failure.",
		});
		expect(pingRes.status).toBe(200);
		expect(await pingRes.json()).toMatchObject({ ok: true, pong: true, webhookId: wh.id });

		// Push to non-matching branch triggers 0 runs.
		const pushOther = await postWebhook(wh.webhookUrl, secret, "push", "deliv-push-other", {
			ref: "refs/heads/wip/experiment",
			after: "1111111111111111111111111111111111111111",
			repository: { full_name: "acme/widgets", default_branch: "main" },
			sender: { login: "alice" },
		});
		expect(pushOther.status).toBe(200);
		expect(await pushOther.json()).toMatchObject({ ok: true, triggeredRuns: [] });

		// Push to matching release/* branch triggers 1 run, and duplicate delivery ID is deduplicated.
		const pushPayload = {
			ref: "refs/heads/release/v2",
			after: "2222222222222222222222222222222222222222",
			repository: { full_name: "acme/widgets", default_branch: "main" },
			sender: { login: "alice" },
		};
		const pushRes = await postWebhook(wh.webhookUrl, secret, "push", "deliv-push-1", pushPayload);
		expect(pushRes.status).toBe(200);
		const pushBody = (await pushRes.json()) as { ok: boolean; triggeredRuns: string[] };
		expect(pushBody.triggeredRuns).toHaveLength(1);

		const dupRes = await postWebhook(wh.webhookUrl, secret, "push", "deliv-push-1", pushPayload);
		expect(dupRes.status).toBe(200);
		expect(await dupRes.json()).toMatchObject({
			ok: true,
			duplicate: true,
			runId: pushBody.triggeredRuns[0],
		});

		// Push tag v1.0.0 triggers a run too.
		const tagRes = await postWebhook(wh.webhookUrl, secret, "push", "deliv-tag-1", {
			ref: "refs/tags/v1.0.0",
			after: "3333333333333333333333333333333333333333",
			repository: { full_name: "acme/widgets", default_branch: "main" },
			sender: { login: "alice" },
		});
		expect(((await tagRes.json()) as { triggeredRuns: string[] }).triggeredRuns).toHaveLength(1);

		// Fork PR is blocked by default.
		const forkPr = await postWebhook(wh.webhookUrl, secret, "pull_request", "deliv-pr-fork-1", {
			action: "opened",
			number: 7,
			repository: { full_name: "acme/widgets" },
			pull_request: {
				number: 7,
				head: {
					sha: "4444444444444444444444444444444444444444",
					ref: "patch-1",
					repo: { full_name: "stranger/widgets" },
				},
				base: { ref: "main", repo: { full_name: "acme/widgets" } },
			},
			sender: { login: "stranger" },
		});
		expect(forkPr.status).toBe(200);
		expect(await forkPr.json()).toMatchObject({
			ok: true,
			ignored: expect.stringContaining("fork pull request blocked"),
		});

		// Same-repo PR open triggers a run, and synchronize cancels the previous run and starts a new one.
		const prOpen = await postWebhook(wh.webhookUrl, secret, "pull_request", "deliv-pr-open", {
			action: "opened",
			number: 42,
			repository: { full_name: "acme/widgets" },
			pull_request: {
				number: 42,
				head: {
					sha: "5555555555555555555555555555555555555555",
					ref: "feat/ci",
					repo: { full_name: "acme/widgets" },
				},
				base: { ref: "main", repo: { full_name: "acme/widgets" } },
			},
			sender: { login: "bob" },
		});
		const prOpenBody = (await prOpen.json()) as { triggeredRuns: string[] };
		expect(prOpenBody.triggeredRuns).toHaveLength(1);
		const firstPrRunId = prOpenBody.triggeredRuns[0];

		const prSync = await postWebhook(wh.webhookUrl, secret, "pull_request", "deliv-pr-sync", {
			action: "synchronize",
			number: 42,
			repository: { full_name: "acme/widgets" },
			pull_request: {
				number: 42,
				head: {
					sha: "6666666666666666666666666666666666666666",
					ref: "feat/ci",
					repo: { full_name: "acme/widgets" },
				},
				base: { ref: "main", repo: { full_name: "acme/widgets" } },
			},
			sender: { login: "bob" },
		});
		const prSyncBody = (await prSync.json()) as { triggeredRuns: string[] };
		expect(prSyncBody.triggeredRuns).toHaveLength(1);
		const secondPrRunId = prSyncBody.triggeredRuns[0];

		const firstDetail = await ci.getCIRun({ runId: firstPrRunId });
		expect(firstDetail.run?.status).toBe("completed");
		expect(firstDetail.run?.conclusion).toBe("cancelled");

		const secondDetail = await ci.getCIRun({ runId: secondPrRunId });
		expect(secondDetail.run?.githubPrNumber).toBe(42);
		expect(secondDetail.run?.githubRepo).toBe("acme/widgets");
		expect(secondDetail.run?.webhookId).toBe(wh.id);
		expect(secondDetail.run?.ref).toBe("refs/pull/42/merge");
		expect(secondDetail.run?.sha).toBe("6666666666666666666666666666666666666666");

		// check_run rerequested bumps the targeted job attempt.
		const targetJobId = secondDetail.jobs[0].id;
		const rerunRes = await postWebhook(wh.webhookUrl, secret, "check_run", "deliv-cr-rerun", {
			action: "rerequested",
			repository: { full_name: "acme/widgets" },
			check_run: { id: 999, external_id: targetJobId },
		});
		expect(rerunRes.status).toBe(200);
		expect(await rerunRes.json()).toMatchObject({
			ok: true,
			rerun: { runId: secondPrRunId, jobId: targetJobId },
		});
		const afterRerun = await ci.getCIRun({ runId: secondPrRunId });
		expect(afterRerun.jobs[0].attempt).toBe(2);

		// Merging PR #42 cancels its active runs and jobs immediately.
		const prMergedRes = await postWebhook(
			wh.webhookUrl,
			secret,
			"pull_request",
			"deliv-pr-merged",
			{
				action: "closed",
				number: 42,
				repository: { full_name: "acme/widgets" },
				pull_request: {
					number: 42,
					merged: true,
					head: {
						sha: "6666666666666666666666666666666666666666",
						ref: "feat/foo",
						repo: { full_name: "acme/widgets" },
					},
					base: { ref: "main", repo: { full_name: "acme/widgets" } },
				},
				sender: { login: "bob" },
			},
		);
		expect(prMergedRes.status).toBe(200);
		expect(await prMergedRes.json()).toMatchObject({
			ok: true,
			event: "pull_request",
			action: "closed",
			merged: true,
			prNumber: 42,
			cancelledRuns: [secondPrRunId],
		});
		const afterMerge = await ci.getCIRun({ runId: secondPrRunId });
		expect(afterMerge.run?.status).toBe("completed");
		expect(afterMerge.run?.conclusion).toBe("cancelled");
		for (const j of afterMerge.jobs) {
			expect(j.status).toBe("completed");
			expect(j.conclusion).toBe("cancelled");
		}

		// Update: allow fork PRs, rotate secret, pause, then delete.
		const updated = await ci.updateCIWebhook({
			id: wh.id,
			allowForkPrs: true,
			rotateSecret: true,
		});
		expect(updated.webhook?.allowForkPrs).toBe(true);
		expect(updated.secret).toMatch(/^whsec_/);
		expect(updated.secret).not.toBe(secret);

		// Old secret is now rejected; new secret works for fork PR!
		const oldSigRes = await postWebhook(wh.webhookUrl, secret, "ping", "deliv-old-sig", {});
		expect(oldSigRes.status).toBe(401);

		const allowedForkRes = await postWebhook(
			wh.webhookUrl,
			updated.secret,
			"pull_request",
			"deliv-pr-fork-2",
			{
				action: "opened",
				number: 8,
				repository: { full_name: "acme/widgets" },
				pull_request: {
					number: 8,
					head: {
						sha: "7777777777777777777777777777777777777777",
						ref: "patch-2",
						repo: { full_name: "stranger/widgets" },
					},
					base: { ref: "main", repo: { full_name: "acme/widgets" } },
				},
				sender: { login: "stranger" },
			},
		);
		const allowedForkBody = (await allowedForkRes.json()) as { triggeredRuns: string[] };
		expect(allowedForkBody.triggeredRuns).toHaveLength(1);
		const forkRunId = allowedForkBody.triggeredRuns[0];

		// Closing PR #8 without merging also cancels its active run immediately.
		const forkClosedRes = await postWebhook(
			wh.webhookUrl,
			updated.secret,
			"pull_request",
			"deliv-pr-fork-closed",
			{
				action: "closed",
				number: 8,
				repository: { full_name: "acme/widgets" },
				pull_request: {
					number: 8,
					merged: false,
					head: {
						sha: "7777777777777777777777777777777777777777",
						ref: "patch-2",
						repo: { full_name: "stranger/widgets" },
					},
					base: { ref: "main", repo: { full_name: "acme/widgets" } },
				},
				sender: { login: "bob" },
			},
		);
		expect(forkClosedRes.status).toBe(200);
		expect(await forkClosedRes.json()).toMatchObject({
			ok: true,
			action: "closed",
			merged: false,
			prNumber: 8,
			cancelledRuns: [forkRunId],
		});
		const afterForkClose = await ci.getCIRun({ runId: forkRunId });
		expect(afterForkClose.run?.status).toBe("completed");
		expect(afterForkClose.run?.conclusion).toBe("cancelled");

		// Pause webhook -> deliveries accepted as ignored without launching runs.
		await ci.updateCIWebhook({ id: wh.id, active: false });
		const pausedRes = await postWebhook(wh.webhookUrl, updated.secret, "ping", "deliv-paused", {});
		expect(await pausedRes.json()).toMatchObject({ ok: true, ignored: "webhook is paused" });

		const shown = await ci.getCIWebhook({ id: wh.id });
		expect(shown.active).toBe(false);
		expect(shown.lastDeliveryId).toBe("deliv-paused");

		const listed = await ci.listCIWebhooks({ project: proj });
		expect(listed.webhooks.map((w) => w.id)).toContain(wh.id);

		const removed = await ci.deleteCIWebhook({ id: wh.id });
		expect(removed.id).toBe(wh.id);
	}, 30_000);
});
