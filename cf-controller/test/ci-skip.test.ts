import { env, runInDurableObject, SELF } from "cloudflare:test";
import { createClient, type Interceptor } from "@connectrpc/connect";
import { createFetchClient } from "@connectrpc/connect/protocol";
import { createTransport } from "@connectrpc/connect/protocol-connect";
import { describe, expect, it } from "vite-plus/test";
import { signGitHubWebhookBody } from "../src/ci-github.ts";
import type { ControllerEnv } from "../src/controller-do.ts";
import { CIRerunMode, CIService, ClusterService } from "../src/gen/hotbed/v1/hotbed_pb.ts";
import { matchesCIJobSelector } from "../src/services/ci.ts";
import { ciReminder } from "../src/reminders.ts";
import type { ControllerStore } from "../src/store/index.ts";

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

describe("matchesCIJobSelector", () => {
	it("matches exact job ID, jobKey, display name, comma matrix labels, and globs", () => {
		const job = { id: "ci-1234/test-1", jobKey: "test", name: "Test (ubuntu, go1.24)" };
		expect(matchesCIJobSelector("ci-1234/test-1", job)).toBe(true);
		expect(matchesCIJobSelector("test", job)).toBe(true);
		expect(matchesCIJobSelector("TEST", job)).toBe(true);
		expect(matchesCIJobSelector("Test (ubuntu, go1.24)", job)).toBe(true);
		expect(matchesCIJobSelector("test (*ubuntu*)", job)).toBe(true);
		expect(matchesCIJobSelector("*go1.2?)", job)).toBe(true);
		expect(matchesCIJobSelector("lint", job)).toBe(false);
		expect(matchesCIJobSelector("*macos*", job)).toBe(false);
	});

	it("does not match uninterpolated dynamic matrix template names on placeholder jobs", () => {
		const placeholder = {
			id: "ci-1234/test",
			jobKey: "test",
			name: "Test (${{ matrix.suite }})",
		};
		expect(matchesCIJobSelector("test", placeholder, true)).toBe(true);
		expect(matchesCIJobSelector("t*st", placeholder, true)).toBe(true);
		expect(matchesCIJobSelector("*matrix*", placeholder, true)).toBe(false);
		expect(matchesCIJobSelector("*linux*", placeholder, true)).toBe(false);
	});
});

describe("CI job skipping (thread pinky-promise waivers)", () => {
	const STATIC_WF = `name: App CI
on: [push, pull_request]
jobs:
  lint:
    name: Lint
    runs-on: ubuntu-24.04
    steps:
      - run: echo lint
  test:
    name: Test (\${{ matrix.suite }})
    runs-on: ubuntu-24.04
    strategy:
      matrix:
        suite: [unit, linux-vm]
    steps:
      - run: echo test
  gate:
    name: Merge Gate
    needs: test
    runs-on: ubuntu-24.04
    steps:
      - run: echo gate
`;

	const DYNAMIC_WF = `name: Dynamic CI
on: [push, pull_request]
jobs:
  changes:
    runs-on: ubuntu-24.04
    outputs:
      matrix: \${{ steps.out.outputs.matrix }}
    steps:
      - id: out
        run: echo ok
  test:
    name: Test (\${{ matrix.name }})
    needs: changes
    runs-on: ubuntu-24.04
    strategy:
      matrix:
        include: \${{ fromJson(needs.changes.outputs.matrix) }}
    steps:
      - run: echo run
`;

	it("skips jobs pre-push by sha and treeSha, respects --fresh and rerun-node, and does not carry over to new trees", async () => {
		const { cluster, ci } = makeClients();
		const proj = `skip-proj-${Date.now()}`;
		await cluster.addProject({ name: proj, repos: ["https://github.com/acme/skip-proj.git"] });

		const sha1 = "1111111111111111111111111111111111111111";
		const sha1Rebased = "2222222222222222222222222222222222222222";
		const tree1 = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa";
		const sha2 = "3333333333333333333333333333333333333333";
		const tree2 = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb";

		const skipped = await ci.skipCIJobs({
			project: proj,
			sha: sha1,
			treeSha: tree1,
			jobs: ["*linux-vm*", "lint"],
			reason: "only touched ui/; lint and linux-vm unaffected",
		});
		expect(skipped.skip?.id).toMatch(/^ciskip-/);
		expect(skipped.skip?.sha).toBe(sha1);
		expect(skipped.skip?.treeSha).toBe(tree1);

		const listed = await ci.listCISkips({ project: proj, sha: sha1.slice(0, 8) });
		expect(listed.skips.map((s) => s.id)).toContain(skipped.skip?.id);

		// Run 1 on exact sha1: lint + Test (linux-vm) are skipped, Test (unit) + gate stay queued.
		const run1 = await ci.startCIRun({
			project: proj,
			workflowYaml: STATIC_WF,
			ref: "refs/heads/feat/ui",
			sha: sha1,
			treeSha: tree1,
		});
		expect(run1.status).toBe("running");
		expect(run1.jobsSkipped).toBe(2);

		const detail1 = await ci.getCIRun({ runId: run1.id });
		const byName = new Map(detail1.jobs.map((j) => [j.name, j]));
		expect(byName.get("Lint")?.conclusion).toBe("skipped");
		expect(byName.get("Lint")?.skipReason).toBe("only touched ui/; lint and linux-vm unaffected");
		expect(byName.get("Lint")?.skipId).toBe(skipped.skip?.id);
		expect(byName.get("Test (linux-vm)")?.conclusion).toBe("skipped");
		expect(byName.get("Test (unit)")?.status).toBe("queued");
		expect(byName.get("Merge Gate")?.status).toBe("queued");

		// Rebased commit with the SAME tree1 still honors the skip rule!
		const runRebased = await ci.startCIRun({
			project: proj,
			workflowYaml: STATIC_WF,
			ref: "refs/heads/feat/ui",
			sha: sha1Rebased,
			treeSha: tree1,
		});
		expect(runRebased.jobsSkipped).toBe(2);

		// A later commit with a DIFFERENT tree2 does NOT inherit the skip!
		const runNewCode = await ci.startCIRun({
			project: proj,
			workflowYaml: STATIC_WF,
			ref: "refs/heads/feat/ui",
			sha: sha2,
			treeSha: tree2,
		});
		expect(runNewCode.jobsSkipped).toBe(0);

		// --fresh bypasses skip rules even on sha1/tree1.
		const runFresh = await ci.startCIRun({
			project: proj,
			workflowYaml: STATIC_WF,
			ref: "refs/heads/feat/ui",
			sha: sha1,
			treeSha: tree1,
			fresh: true,
		});
		expect(runFresh.jobsSkipped).toBe(0);

		// rerun-node clears skip metadata and re-queues a previously skipped job.
		const rerunDetail = await ci.rerunCINodes({
			runId: run1.id,
			mode: CIRerunMode.CI_RERUN_MODE_SINGLE,
			jobKey: "lint",
		});
		const lintAfterRerun = rerunDetail.jobs.find((j) => j.jobKey === "lint");
		expect(lintAfterRerun?.status).toBe("queued");
		expect(lintAfterRerun?.conclusion).toBe("");
		expect(lintAfterRerun?.skipReason).toBe("");
		expect(lintAfterRerun?.skipId).toBe("");
		expect(lintAfterRerun?.attempt).toBe(2);

		// Skipping only one matrix leg does NOT skip downstream `gate` when the sibling leg passes!
		const stub = (env as unknown as ControllerEnv).CONTROLLER.getByName("default");
		await runInDurableObject(stub, async (instance) => {
			const doAny = instance as unknown as {
				store: ControllerStore;
				ciRunner: { settleCI(): Promise<void> };
			};
			const unitJob = doAny.store.ci.listJobs(run1.id).find((j) => j.name === "Test (unit)")!;
			doAny.store.ci.updateJob(unitJob.id, {
				status: "completed",
				conclusion: "success",
				startedAt: 1000,
				endedAt: 2000,
				durationMs: 1000,
			});
			await doAny.ciRunner.settleCI();
			const gateJob = doAny.store.ci.listJobs(run1.id).find((j) => j.jobKey === "gate")!;
			expect(gateJob.status).toBe("queued");
			expect(gateJob.conclusion).toBe("");
		});

		// Delete skip rule via deleteCISkip.
		await ci.deleteCISkip({ id: skipped.skip!.id });
		const afterDel = await ci.listCISkips({ project: proj, sha: sha1 });
		expect(afterDel.skips).toHaveLength(0);

		await ci.cancelCIRun({ runId: run1.id });
		await ci.cancelCIRun({ runId: runRebased.id });
		await ci.cancelCIRun({ runId: runNewCode.id });
		await ci.cancelCIRun({ runId: runFresh.id });
	});

	it("skips dynamic matrix legs by glob during expansion and whole dynamic jobs upfront", async () => {
		const { cluster, ci } = makeClients();
		const proj = `skip-dyn-${Date.now()}`;
		await cluster.addProject({ name: proj, repos: ["https://github.com/acme/skip-dyn.git"] });

		const sha = "4444444444444444444444444444444444444444";
		const tree = "cccccccccccccccccccccccccccccccccccccccc";

		// Skip only legs matching `*vm*` — placeholder must stay queued until `changes` finishes!
		await ci.skipCIJobs({
			project: proj,
			sha,
			treeSha: tree,
			jobs: ["*vm*"],
			reason: "no VM code touched",
		});

		const run = await ci.startCIRun({
			project: proj,
			workflowYaml: DYNAMIC_WF,
			ref: "refs/heads/feat/dyn",
			sha,
			treeSha: tree,
		});
		expect(run.jobsSkipped).toBe(0);

		const stub = (env as unknown as ControllerEnv).CONTROLLER.getByName("default");
		await runInDurableObject(stub, async (instance) => {
			const doAny = instance as unknown as {
				store: ControllerStore;
				ciRunner: { settleCI(): Promise<void> };
			};
			const changesJob = doAny.store.ci.listJobs(run.id).find((j) => j.jobKey === "changes")!;
			doAny.store.ci.updateJob(changesJob.id, {
				status: "completed",
				conclusion: "success",
				outputsJson: JSON.stringify({
					matrix: JSON.stringify([{ name: "linux-vm" }, { name: "unit" }]),
				}),
				startedAt: 1000,
				endedAt: 2000,
				durationMs: 1000,
			});
			await doAny.ciRunner.settleCI();
		});

		const detail = await ci.getCIRun({ runId: run.id });
		const byName = new Map(detail.jobs.map((j) => [j.name, j]));
		expect(byName.get("Test (linux-vm)")?.status).toBe("completed");
		expect(byName.get("Test (linux-vm)")?.conclusion).toBe("skipped");
		expect(byName.get("Test (linux-vm)")?.skipReason).toBe("no VM code touched");
		expect(byName.get("Test (unit)")?.status).toBe("queued");

		await ci.cancelCIRun({ runId: run.id });

		// Now skip --all for another commit: completes in 0ms without even running `changes`.
		const shaAll = "5555555555555555555555555555555555555555";
		await ci.skipCIJobs({
			project: proj,
			sha: shaAll,
			allJobs: true,
			reason: "trivial rebase conflict in README.md; CI passed prior to rebase",
		});
		const runAll = await ci.startCIRun({
			project: proj,
			workflowYaml: DYNAMIC_WF,
			ref: "refs/heads/feat/dyn-all",
			sha: shaAll,
		});
		expect(runAll.status).toBe("completed");
		expect(runAll.conclusion).toBe("success");
		expect(runAll.jobsSkipped).toBe(runAll.jobsTotal);
	});

	it("applies mid-run skip immediately to active runs without overwriting completed pass/fail, and rejects bad --run selectors", async () => {
		const { cluster, ci } = makeClients();
		const proj = `skip-mid-${Date.now()}`;
		await cluster.addProject({ name: proj, repos: ["https://github.com/acme/skip-mid.git"] });

		const sha = "6666666666666666666666666666666666666666";
		const run = await ci.startCIRun({
			project: proj,
			workflowYaml: STATIC_WF,
			ref: "refs/heads/feat/mid",
			sha,
		});

		// Typo in --job when --run is explicitly given must fail hard.
		await expect(
			ci.skipCIJobs({
				runId: run.id,
				jobs: ["nonexistent-job"],
				reason: "typo test",
			}),
		).rejects.toThrow(/no job in run/);

		// Mark `lint` as already passed and `test-0` (unit) as already failed; leave `test-1` (linux-vm) queued.
		const stub = (env as unknown as ControllerEnv).CONTROLLER.getByName("default");
		await runInDurableObject(stub, async (instance) => {
			const doAny = instance as unknown as { store: ControllerStore };
			for (const j of doAny.store.ci.listJobs(run.id)) {
				if (j.jobKey === "lint") {
					doAny.store.ci.updateJob(j.id, {
						status: "completed",
						conclusion: "success",
						startedAt: 1000,
						endedAt: 1500,
						durationMs: 500,
					});
				} else if (j.name === "Test (unit)") {
					doAny.store.ci.updateJob(j.id, {
						status: "completed",
						conclusion: "failure",
						startedAt: 1000,
						endedAt: 1800,
						durationMs: 800,
						errorMsg: "real test failure",
					});
				}
			}
		});

		// Call skipCIJobs(--all) targeting this commit (without --run): skips remaining queued/running jobs,
		// preserves completed success and failure, and settles the run!
		const resp = await ci.skipCIJobs({
			project: proj,
			sha,
			allJobs: true,
			reason: "stop remaining queued jobs",
		});
		expect(resp.affectedRunIds).toContain(run.id);
		expect(resp.skippedJobIds).toHaveLength(2); // Test (linux-vm) + Merge Gate

		const detail = await ci.getCIRun({ runId: run.id });
		const byName = new Map(detail.jobs.map((j) => [j.name, j]));
		expect(byName.get("Lint")?.conclusion).toBe("success");
		expect(byName.get("Test (unit)")?.conclusion).toBe("failure");
		expect(byName.get("Test (linux-vm)")?.conclusion).toBe("skipped");
		expect(byName.get("Merge Gate")?.conclusion).toBe("skipped");
		expect(detail.run?.status).toBe("completed");
		expect(detail.run?.conclusion).toBe("failure");
	});

	it("prefers real reusable passing results over skip rules and honors pre-registered skips on GitHub PR webhooks", async () => {
		const { cluster, ci } = makeClients();
		const proj = `skip-wh-${Date.now()}`;
		await cluster.addProject({ name: proj, repos: ["https://github.com/acme/skip-wh.git"] });

		const wfYaml = `name: PR Gate
on: [push, pull_request]
jobs:
  lint:
    runs-on: ubuntu-24.04
    steps:
      - run: echo lint
  test:
    runs-on: ubuntu-24.04
    steps:
      - run: echo test
`;
		await ci.registerCIWorkflow({
			name: "pr-gate",
			project: proj,
			workflowYaml: wfYaml,
			workflowFile: ".github/workflows/ci.yml",
		});
		const createdWh = await ci.createCIWebhook({
			project: proj,
			githubRepo: "acme/skip-wh",
			reportMode: "none",
		});

		const sha = "7777777777777777777777777777777777777777";
		const tree = "dddddddddddddddddddddddddddddddddddddddd";

		// Seed a real passing attempt for `lint` on sha.
		const preRun = await ci.startCIRun({
			project: proj,
			workflowYaml: wfYaml,
			ref: "refs/heads/feat/wh",
			sha,
		});
		const stub = (env as unknown as ControllerEnv).CONTROLLER.getByName("default");
		await runInDurableObject(stub, async (instance) => {
			const doAny = instance as unknown as { store: ControllerStore };
			const lintJob = doAny.store.ci.listJobs(preRun.id).find((j) => j.jobKey === "lint")!;
			doAny.store.ci.updateJob(lintJob.id, {
				status: "completed",
				conclusion: "success",
				startedAt: 1000,
				endedAt: 1500,
				durationMs: 500,
			});
		});
		await ci.cancelCIRun({ runId: preRun.id });

		// Thread skips ALL jobs for this commit before pushing PR.
		await ci.skipCIJobs({
			project: proj,
			sha,
			treeSha: tree,
			allJobs: true,
			reason: "docs-only update after rebase",
		});

		// Deliver a real signed GitHub pull_request webhook for sha.
		const payload = JSON.stringify({
			action: "opened",
			number: 42,
			repository: { full_name: "acme/skip-wh" },
			sender: { login: "ramon" },
			pull_request: {
				number: 42,
				head: { sha, ref: "feat/wh", repo: { full_name: "acme/skip-wh" } },
				// Without a commit to merge into, the run tests the head as preRun did.
				base: { ref: "main", repo: { full_name: "acme/skip-wh" } },
			},
		});
		const sig = await signGitHubWebhookBody(createdWh.secret, payload);
		const webhookUrl = new URL(createdWh.webhook!.webhookUrl, "https://controller.test").href;
		const res = await SELF.fetch(webhookUrl, {
			method: "POST",
			headers: {
				"Content-Type": "application/json",
				"X-GitHub-Event": "pull_request",
				"X-GitHub-Delivery": `deliv-skip-${Date.now()}`,
				"X-Hub-Signature-256": sig,
			},
			body: payload,
		});
		expect(res.status).toBe(200);
		const body = (await res.json()) as { triggeredRuns: string[] };
		expect(body.triggeredRuns).toHaveLength(1);

		const whDetail = await ci.getCIRun({ runId: body.triggeredRuns[0]! });
		expect(whDetail.run?.status).toBe("completed");
		expect(whDetail.run?.conclusion).toBe("success");
		expect(whDetail.run?.jobsReused).toBe(1);
		expect(whDetail.run?.jobsSkipped).toBe(1);

		const lintJob = whDetail.jobs.find((j) => j.jobKey === "lint")!;
		const testJob = whDetail.jobs.find((j) => j.jobKey === "test")!;
		// Real pass won over skip!
		expect(lintJob.conclusion).toBe("success");
		expect(lintJob.reusedFromRunId).toBe(preRun.id);
		// Unrun job was skipped cleanly with reason!
		expect(testJob.conclusion).toBe("skipped");
		expect(testJob.skipReason).toBe("docs-only update after rebase");
		// Skipped job must NOT be reusable.
		expect(testJob.reusable).toBe(false);
	});

	it("validates invalid skip requests clearly", async () => {
		const { cluster, ci } = makeClients();
		const proj = `skip-val-${Date.now()}`;
		await cluster.addProject({ name: proj, repos: ["https://github.com/acme/skip-val.git"] });
		const sha = "8888888888888888888888888888888888888888";

		await expect(
			ci.skipCIJobs({ project: proj, sha, allJobs: true, reason: "   " }),
		).rejects.toThrow(/--reason is required/);

		await expect(ci.skipCIJobs({ project: proj, sha, reason: "no selector" })).rejects.toThrow(
			/pass --all or at least one --job/,
		);

		await expect(
			ci.skipCIJobs({ project: proj, sha, allJobs: true, jobs: ["test"], reason: "both" }),
		).rejects.toThrow(/cannot combine --all with --job/);

		await expect(
			ci.skipCIJobs({ project: proj, sha: "not-a-sha", allJobs: true, reason: "bad sha" }),
		).rejects.toThrow(/40-character/);

		await expect(
			ci.skipCIJobs({ project: proj, allJobs: true, reason: "no sha or run" }),
		).rejects.toThrow(/sha, tree_sha, or --run is required/);
	});

	it("advertises hotbed ci skip actively in session-start CI reminders", () => {
		const msg = ciReminder();
		expect(msg).toContain("hotbed ci skip");
		expect(msg).toContain("PR");
		expect(msg).toContain("rebasing");
	});

	it("tells agents to let CI run its own checks rather than run them by hand", () => {
		const msg = ciReminder();
		expect(msg).toContain("Never run by hand");
		expect(msg).toContain("hotbed ci covers");
		expect(msg).toContain("--allow-ci-step");
	});
});

it.each([
	["pull_request:", "ready_for_review", 0],
	["pull_request:", "reopened", 1],
	["pull_request:\n    types: [ready_for_review]", "ready_for_review", 1],
	["pull_request:\n    types: [ready_for_review]", "synchronize", 0],
] as const)("filters PR activity for %s on %s", async (trigger, action, count) => {
	const { cluster, ci } = makeClients();
	const project = `activity-${Date.now()}`;
	const githubRepo = `acme/${project}`;
	await cluster.addProject({ name: project, repos: [`https://github.com/${githubRepo}.git`] });
	await ci.registerCIWorkflow({
		name: "gate",
		project,
		workflowYaml: `name: Gate
on:
  ${trigger}
jobs:
  lint:
    runs-on: ubuntu-24.04
    steps:
      - run: echo lint
`,
		workflowFile: ".github/workflows/gate.yml",
	});
	const wh = await ci.createCIWebhook({ project, githubRepo, reportMode: "none" });
	const repo = { full_name: githubRepo };
	const payload = JSON.stringify({
		action,
		number: 42,
		repository: repo,
		pull_request: {
			number: 42,
			head: { sha: "a".repeat(40), ref: "feature", repo },
			base: { ref: "main", sha: "b".repeat(40), repo },
		},
	});
	const res = await SELF.fetch(new URL(wh.webhook!.webhookUrl, "https://controller.test").href, {
		method: "POST",
		headers: {
			"Content-Type": "application/json",
			"X-GitHub-Event": "pull_request",
			"X-GitHub-Delivery": project,
			"X-Hub-Signature-256": await signGitHubWebhookBody(wh.secret, payload),
		},
		body: payload,
	});
	expect(res.status).toBe(200);
	const body = (await res.json()) as { triggeredRuns: string[] };
	expect(body.triggeredRuns).toHaveLength(count);
});
