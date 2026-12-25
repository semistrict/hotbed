import { SELF } from "cloudflare:test";
import { createClient, type Interceptor } from "@connectrpc/connect";
import { createFetchClient } from "@connectrpc/connect/protocol";
import { createTransport } from "@connectrpc/connect/protocol-connect";
import { describe, expect, it } from "vite-plus/test";
import {
	argvCommands,
	coverEvents,
	coveringJobs,
	shellCommands,
	staticExpr,
	type CoverEvent,
} from "../src/ci-covers.ts";
import { parseWorkflowPlan } from "../src/ci-yaml.ts";
import { CIService, ClusterService } from "../src/gen/hotbed/v1/hotbed_pb.ts";

// hotbed's own build.yml, cut down: a Linux and a macOS job running the same
// checks, a multi-line step, and a gated downstream job.
const BUILD_YML = `
name: build
on:
  push:
    branches: [main]
jobs:
  test-linux:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v4
      - name: Build cf-controller
        run: |
          pnpm -C cf-controller install --frozen-lockfile
          pnpm -C cf-controller run build
      - name: Vet
        run: go vet ./...
      - name: Test
        run: go test -race -skip '^TestSimulation$' ./...
  test-macos:
    runs-on: macos-15
    steps:
      - uses: actions/checkout@v4
      - name: Vet
        run: go vet ./...
  release:
    needs: [test-linux]
    runs-on: ubuntu-latest
    environment: release
    steps:
      - run: ./scripts/release.sh
  deploy:
    needs: [release]
    if: needs.release.outputs.published == 'true'
    runs-on: ubuntu-latest
    steps:
      - run: ./scripts/deploy.sh
`;

const PUSH: CoverEvent[] = ["push"];
const BOTH: CoverEvent[] = ["pull_request", "push"];

function covers(yaml: string, args: string[], events = BOTH, exclude: string[] = []) {
	return coveringJobs(parseWorkflowPlan(yaml), events, args, exclude);
}

describe("shellCommands", () => {
	it("reads a script as a shell does: quotes, continuations, comments, separators", () => {
		expect(
			shellCommands(`set -euo pipefail
# build it
go test -race \\
  -skip '^TestSimulation$' ./...  # all but the simulation
echo "a  b" && make; ls $(pwd)/x | wc -l`),
		).toEqual([
			["go", "test", "-race", "-skip", "^TestSimulation\\$", "./..."],
			["echo", "a\\ \\ b"],
			["make"],
			["ls", "$(pwd)/x", "\u0000|", "wc", "-l"],
		]);
	});

	it("keeps set commands that are not shell options", () => {
		expect(shellCommands("set -- a b")).toEqual([["set", "--", "a", "b"]]);
		expect(shellCommands("set -e\nset -o pipefail")).toEqual([]);
	});

	it("refuses what it does not follow, so it matches nothing", () => {
		expect(shellCommands("cat <<EOF\nhi\nEOF")).toBeNull();
		expect(shellCommands("echo 'unterminated")).toBeNull();
		expect(shellCommands("echo $(unterminated")).toBeNull();
	});

	it("tells a literal from an expansion or an operator, however it is quoted", () => {
		const same = (a: string, b: string) =>
			expect(shellCommands(a), `${a} vs ${b}`).toEqual(shellCommands(b));
		const differ = (a: string, b: string) =>
			expect(shellCommands(a), `${a} vs ${b}`).not.toEqual(shellCommands(b));
		same("go test -skip '^TestX$' ./...", 'go test -skip "^TestX\\$" ./...');
		same("echo 'a b'", "echo a\\ b");
		differ("make $(cat target)", "make '$(cat target)'");
		differ('make "$(cat target)"', "make $(cat target)");
		differ("make $TARGET", "make '$TARGET'");
		differ('make "$TARGET"', "make $TARGET");
		differ("echo a | wc", "echo a '|' wc");
		differ("ls *.go", "ls '*.go'");
		same("make $TARGET'Unit'", "make ${TARGET}Unit");
		differ("make $TARGET'Unit'", "make $TARGETUnit");
		same('make "$TARGET"x', 'make "${TARGET}"x');
		differ("make test 2>log", "make test 2 >log");
		same("make test 2>log", "make test 2> log");
	});
});

describe("argvCommands", () => {
	it("reads a shell's -c script, and any other vector as one command of literal words", () => {
		expect(argvCommands(["go", "vet", "./..."])).toEqual([["go", "vet", "./..."]]);
		expect(argvCommands(["/bin/bash", "-o", "pipefail", "-lc", "go vet ./... && make"])).toEqual([
			["go", "vet", "./..."],
			["make"],
		]);
		expect(argvCommands(["bash", "scripts/test.sh"])).toEqual([["bash", "scripts/test.sh"]]);
		// An argument vector runs no pipeline and expands nothing.
		expect(argvCommands(["echo", "a", "|", "wc"])).not.toEqual(shellCommands("echo a | wc"));
		expect(argvCommands(["make", "$(cat target)"])).toEqual(shellCommands("make '$(cat target)'"));
	});

	it("runs nothing under noexec, in the run or in CI's step", () => {
		expect(argvCommands(["bash", "-n", "-c", "make test"])).toBeNull();
		expect(argvCommands(["bash", "-nc", "make test"])).toBeNull();
		expect(argvCommands(["sh", "-o", "noexec", "-c", "make test"])).toBeNull();
		expect(shellCommands("set -n\nmake test")).toBeNull();
		expect(shellCommands("set -o noexec\nmake test")).toBeNull();
		expect(argvCommands(["bash", "-e", "-c", "make test"])).toEqual([["make", "test"]]);
	});

	it("refuses a script given positional parameters", () => {
		expect(argvCommands(["bash", "-c", 'go test "$1"', "sh", "./x"])).toBeNull();
	});
});

describe("coverEvents", () => {
	const triggers = (on: string) =>
		parseWorkflowPlan(`on:\n${on}\njobs:\n  a:\n    steps:\n      - run: x\n`).triggers;
	const asRegistered = (on: string) => {
		const t = triggers(on);
		return { pullRequest: t.pullRequest, pushBranches: t.pushBranches };
	};
	const events = (on: string, registered = on) =>
		coverEvents(triggers(on), asRegistered(registered));
	it("counts any pull request and a push to any branch, never a push to main alone", () => {
		expect(events("  pull_request:\n  push:")).toEqual(["pull_request", "push"]);
		expect(events("  push:\n    branches: [main]")).toEqual([]);
		expect(events("  push:\n    branches: ['**']")).toEqual(["push"]);
		expect(events("  push:\n    branches: ['**', '!wip/**']")).toEqual([]);
		expect(events("  workflow_dispatch:")).toEqual([]);
	});

	it("leaves out a pull request filtered by base branch: the one it targets is unknown", () => {
		expect(events("  pull_request:\n    branches: [main]")).toEqual([]);
		expect(events("  pull_request:\n    types: [ready_for_review]")).toEqual([]);
		expect(events("  pull_request:\n    types: [opened]")).toEqual([]);
	});

	it("needs the registration to take the event too, as the webhook checks it first", () => {
		expect(events("  pull_request:\n  push:", "  push:\n    branches: [main]")).toEqual([]);
		expect(events("  push:\n    branches: [main]", "  pull_request:\n  push:")).toEqual([]);
		expect(events("  pull_request:", "  pull_request:\n  push:")).toEqual(["pull_request"]);
	});
});

describe("staticExpr", () => {
	it("knows only the event's name, the matrix and functions of them before a run", () => {
		expect(staticExpr("github.event_name == 'pull_request'")).toBe(true);
		expect(staticExpr("matrix.part == 'lint' && success()")).toBe(true);
		expect(staticExpr("needs.changes.outputs.go == 'true'")).toBe(false);
		expect(staticExpr("github.ref == 'refs/heads/main'")).toBe(false);
		expect(staticExpr("env.CI == 'true'")).toBe(false);
		expect(staticExpr("contains(github.event.head_commit.message, 'x')")).toBe(false);
		expect(staticExpr("strategy.job-index == 0")).toBe(false);
		// A string literal is no reference.
		expect(staticExpr("github.event_name == 'needs.x'")).toBe(true);
	});
});

describe("coveringJobs", () => {
	it("names the Linux job whose whole step a command is", () => {
		const got = covers(BUILD_YML, ["go", "vet", "./..."], PUSH);
		expect(got).toEqual([
			{
				jobKey: "test-linux",
				jobName: "test-linux",
				matrix: {},
				steps: [{ index: 2, name: "Vet", run: "go vet ./..." }],
				events: ["push"],
				reusable: true,
			},
		]);
	});

	it("matches a step however it is quoted, and several steps in any order", () => {
		const test = ["go", "test", "-race", "-skip", "^TestSimulation$", "./..."];
		expect(covers(BUILD_YML, test, PUSH).map((j) => j.jobKey)).toEqual(["test-linux"]);
		const both = covers(
			BUILD_YML,
			["bash", "-c", "go test -race -skip '^TestSimulation$' ./... && go vet ./..."],
			PUSH,
		);
		expect(both[0]?.steps.map((s) => s.name)).toEqual(["Vet", "Test"]);
		const build = covers(
			BUILD_YML,
			[
				"sh",
				"-c",
				"pnpm -C cf-controller install --frozen-lockfile; pnpm -C cf-controller run build",
			],
			PUSH,
		);
		expect(build[0]?.steps.map((s) => s.index)).toEqual([1]);
	});

	it("never takes a narrower or different command for a CI step", () => {
		for (const args of [
			["go", "test", "-race", "-run", "TestFoo", "./cmd/hotbed"], // one test
			["go", "vet", "./cmd/..."], // one package
			["go", "vet", "-v", "./..."], // an extra flag
			["pnpm", "-C", "cf-controller", "run", "build"], // half a step
			["bash", "-c", "go vet ./... && go test -race -run TestFoo ./..."], // a step and something else
			["bash", "-c", "go vet ./... && go vet ./..."], // a step twice
		]) {
			expect(covers(BUILD_YML, args, PUSH), args.join(" ")).toEqual([]);
		}
	});

	it("leaves out what may not run: gated or downstream jobs, deployments, other events", () => {
		expect(covers(BUILD_YML, ["./scripts/release.sh"], PUSH)).toEqual([]); // environment
		expect(covers(BUILD_YML, ["./scripts/deploy.sh"], PUSH)).toEqual([]); // needs outputs
		const yaml = `
on: [pull_request, push]
jobs:
  changes:
    runs-on: ubuntu-latest
    steps:
      - run: ./ci-matrix.py
  go:
    needs: [changes]
    if: needs.changes.outputs.go == 'true'
    runs-on: ubuntu-latest
    steps:
      - run: go vet ./...
  after-go:
    needs: [go]
    runs-on: ubuntu-latest
    steps:
      - run: go build ./...
  pr-only:
    if: github.event_name == 'pull_request'
    runs-on: ubuntu-latest
    steps:
      - run: make lint
      - if: github.ref == 'refs/heads/main'
        run: make main-only
`;
		expect(covers(yaml, ["go", "vet", "./..."])).toEqual([]);
		expect(covers(yaml, ["go", "build", "./..."])).toEqual([]);
		expect(covers(yaml, ["./ci-matrix.py"])[0]?.events).toEqual(["pull_request", "push"]);
		expect(covers(yaml, ["make", "lint"])[0]?.events).toEqual(["pull_request"]);
		expect(covers(yaml, ["make", "lint"], PUSH)).toEqual([]);
		expect(covers(yaml, ["make", "main-only"])).toEqual([]);
	});

	it("matches the cells of a static matrix whose steps run, never a dynamic matrix", () => {
		const yaml = `
on: pull_request
jobs:
  check:
    name: check (\${{ matrix.part }})
    runs-on: ubuntu-latest
    strategy:
      matrix:
        part: [lint, unit]
    steps:
      - if: matrix.part == 'lint'
        run: cargo clippy --all-targets
      - run: cargo test --\${{ matrix.part }}
  dyn:
    needs: [check]
    runs-on: ubuntu-latest
    strategy:
      matrix:
        include: \${{ fromJson(needs.check.outputs.cells) }}
    steps:
      - run: cargo clippy --all-targets
`;
		const clippy = covers(yaml, ["cargo", "clippy", "--all-targets"]);
		expect(clippy.map((j) => [j.jobName, j.matrix])).toEqual([["check (lint)", { part: "lint" }]]);
		expect(covers(yaml, ["cargo", "test", "--unit"]).map((j) => j.jobName)).toEqual([
			"check (unit)",
		]);
	});

	it("needs the step's directory, and a step that changes directory comes last", () => {
		const yaml = `
on: pull_request
defaults:
  run:
    working-directory: ui
jobs:
  ui:
    runs-on: ubuntu-latest
    steps:
      - run: pnpm test
      - working-directory: .
        run: go vet ./...
      - shell: python
        run: print("hi")
      - shell: bash -n {0}
        working-directory: .
        run: make syntax
      - shell: bash --noprofile --norc -eo pipefail {0}
        working-directory: .
        run: make strict
`;
		expect(covers(yaml, ["pnpm", "test"])).toEqual([]);
		expect(
			covers(yaml, ["bash", "-c", "cd ui && pnpm test"])[0]?.steps.map((s) => s.index),
		).toEqual([0]);
		expect(
			covers(yaml, ["bash", "-c", "go vet ./... && cd ui && pnpm test"])[0]?.steps.length,
		).toBe(2);
		expect(covers(yaml, ["bash", "-c", "cd ui && pnpm test && go vet ./..."])).toEqual([]);
		expect(covers(yaml, ["python", "-c", 'print("hi")'])).toEqual([]);
		expect(covers(yaml, ["make", "syntax"])).toEqual([]);
		expect(covers(yaml, ["make", "strict"])[0]?.steps.map((s) => s.index)).toEqual([4]);
	});

	it("evaluates a job's if: for each cell, and counts nothing downstream of a job that may be skipped", () => {
		const yaml = `
on: pull_request
jobs:
  plan:
    runs-on: ubuntu-latest
    strategy:
      matrix:
        include: \${{ fromJson('[]') }}
    steps:
      - run: echo plan
  after-plan:
    needs: [plan]
    if: always()
    runs-on: ubuntu-latest
    steps:
      - run: make after
  parts:
    if: matrix.part != 'unit'
    runs-on: ubuntu-latest
    strategy:
      matrix:
        part: [lint, unit]
    steps:
      - run: make \${{ matrix.part }}
`;
		expect(covers(yaml, ["make", "after"])).toEqual([]);
		expect(covers(yaml, ["make", "unit"])).toEqual([]);
		expect(covers(yaml, ["make", "lint"]).map((j) => j.jobName)).toEqual(["parts"]);
	});

	it("leaves strategy.* unfilled in a script, as the runner does not fill all of it", () => {
		const yaml = `
on: pull_request
jobs:
  shard:
    runs-on: ubuntu-latest
    strategy:
      matrix:
        n: [a, b]
    steps:
      - run: ./test --shard=\${{ strategy.job-index }}
`;
		expect(covers(yaml, ["./test", "--shard=0"])).toEqual([]);
		expect(covers(yaml, ["./test", "--shard="])).toEqual([]);
	});

	it("searches repeated steps without blowing up", () => {
		const steps = Array.from(
			{ length: 14 },
			(_, i) => `      - name: s${i}\n        run: make check`,
		).join("\n");
		const yaml = `on: pull_request\njobs:\n  many:\n    runs-on: ubuntu-latest\n    steps:\n${steps}\n`;
		const script = [...Array.from({ length: 14 }, () => "make check"), "make other"].join(" && ");
		const started = Date.now();
		expect(covers(yaml, ["bash", "-c", script])).toEqual([]);
		expect(Date.now() - started).toBeLessThan(1000);
		expect(
			covers(yaml, ["bash", "-c", "make check && make check"])[0]?.steps.map((s) => s.name),
		).toEqual(["s0", "s1"]);
	});

	it("leaves out jobs the registration excludes", () => {
		expect(covers(BUILD_YML, ["go", "vet", "./..."], PUSH, ["test-linux"])).toEqual([]);
	});

	it("says a pass is reusable unless the job reads run context or takes something from a job that does", () => {
		const yaml = (env: string) => `
on: pull_request
${env}
jobs:
  build:
    runs-on: ubuntu-latest
    steps:
      - run: make build
  test:
    needs: [build]
    runs-on: ubuntu-latest
    steps:
      - run: make test
`;
		expect(covers(yaml(""), ["make", "test"])[0]?.reusable).toBe(true);
		expect(covers(yaml("env:\n  STAMP: ${{ github.sha }}"), ["make", "test"])[0]?.reusable).toBe(
			false,
		);
		const upstreamReads = yaml("").replace(
			"      - run: make build",
			"      - run: make build STAMP=${{ github.sha }}",
		);
		expect(covers(upstreamReads, ["make", "test"])[0]?.reusable).toBe(true);
		for (const taken of [
			"env:\n      BUILT: ${{ needs.build.outputs.path }}",
			"env:\n      BUILT: ${{ toJSON(needs) }}",
		]) {
			const consumes = upstreamReads.replace("needs: [build]", `needs: [build]\n    ${taken}`);
			expect(covers(consumes, ["make", "test"])[0]?.reusable, taken).toBe(false);
		}
		const artifact = upstreamReads
			.replace("  test:", "      - uses: actions/upload-artifact@v4\n  test:")
			.replace(
				"      - run: make test",
				"      - uses: actions/download-artifact@v4\n      - run: make test",
			);
		expect(covers(artifact, ["make", "test"])[0]?.reusable).toBe(false);
	});
});

const OWNER_TOKEN = "test-owner-secret";

function ciClients() {
	const auth: Interceptor = (next) => async (req) => {
		req.header.set("Authorization", `Bearer ${OWNER_TOKEN}`);
		req.header.set("X-Hotbed-Host", "macbook");
		return next(req);
	};
	const transport = createTransport({
		httpClient: createFetchClient((input, init) => SELF.fetch(input, init)),
		baseUrl: "https://controller.test",
		useBinaryFormat: true,
		interceptors: [auth],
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

describe("FindCoveringCIJobs", () => {
	it("names only the jobs a webhook runs before a change lands, as the checkout has them", async () => {
		const { cluster, ci } = ciClients();
		const project = `covers-${crypto.randomUUID().slice(0, 8)}`;
		await cluster.addProject({ name: project, repos: ["https://github.com/acme/widgets.git"] });
		const prYaml = BUILD_YML.replace("on:\n  push:\n    branches: [main]", "on:\n  pull_request:");
		const file = ".github/workflows/build.yml";
		await ci.registerCIWorkflow({
			name: "build",
			project,
			workflowFile: file,
			workflowYaml: prYaml,
		});
		// As the CLI sends it from a checkout of the project's repo.
		const vet = {
			project,
			args: ["go", "vet", "./..."],
			checkoutRemote: "github.com/acme/widgets",
		};

		// Registered but run by nothing without a webhook.
		expect((await ci.findCoveringCIJobs(vet)).jobs).toEqual([]);

		const hook = await ci.createCIWebhook({ project, reportMode: "none" });
		const res = await ci.findCoveringCIJobs(vet);
		expect(res.project).toBe(project);
		expect(
			res.jobs.map((j) => ({
				workflow: j.workflow,
				workflowName: j.workflowName,
				jobKey: j.jobKey,
				steps: j.steps.map((s) => [s.index, s.name, s.run]),
				events: j.events,
				reusable: j.reusable,
			})),
		).toEqual([
			{
				workflow: "build",
				workflowName: "build",
				jobKey: "test-linux",
				steps: [[2, "Vet", "go vet ./..."]],
				events: ["pull_request"],
				reusable: true,
			},
		]);
		expect((await ci.findCoveringCIJobs({ project, args: ["go", "vet", "./x"] })).jobs).toEqual([]);

		// The checkout's copy of the workflow is what CI runs for the change; a
		// workflow file the checkout lacks is read as registered.
		const changed = prYaml.replace("run: go vet ./...", "run: go vet -v ./...");
		expect(
			(await ci.findCoveringCIJobs({ ...vet, checkoutWorkflows: { [file]: changed } })).jobs,
		).toEqual([]);
		expect(
			(
				await ci.findCoveringCIJobs({
					...vet,
					checkoutWorkflows: { ".github/workflows/x.yml": "" },
				})
			).jobs.length,
		).toBe(1);

		// A copy that changes the workflow but still runs the step: covered,
		// and said to be changed (hotbed ci trigger would run the registered one).
		const commented = `# changed\n${prYaml}`;
		const changedCopy = await ci.findCoveringCIJobs({
			...vet,
			checkoutWorkflows: { [file]: commented },
		});
		expect(changedCopy.jobs.map((j) => j.workflowChanged)).toEqual([true]);
		expect(res.jobs.map((j) => j.workflowChanged)).toEqual([false]);

		// A workflow registered outside .github/workflows cannot be read from a
		// checkout, so what CI runs of it is unknown: it is left out.
		await ci.registerCIWorkflow({
			name: "custom",
			project,
			workflowFile: "ci/checks.yml",
			workflowYaml: prYaml.replace("name: build", "name: custom"),
		});
		const checkouts: Record<string, string>[] = [{}, { [file]: prYaml }];
		for (const checkoutWorkflows of checkouts) {
			expect(
				(await ci.findCoveringCIJobs({ ...vet, checkoutWorkflows })).jobs.map((j) => j.workflow),
			).toEqual(["build"]);
		}
		await ci.unregisterCIWorkflow({ project, name: "custom" });

		// A checkout of a repo the project does not hold (hotbed ci covers -p
		// PROJECT run from another repo's checkout) says nothing about the
		// project's workflows: the project's repo and registered copies are used.
		const removed = prYaml.replace("run: go vet ./...", "run: go vet -v ./...");
		const elsewhere = await ci.findCoveringCIJobs({
			...vet,
			checkoutRemote: "github.com/acme/other",
			checkoutWorkflows: { [file]: removed },
		});
		expect(elsewhere.jobs.map((j) => j.jobKey)).toEqual(["test-linux"]);
		// A checkout of the project's repo is the change: its copy is what CI runs.
		const here = await ci.findCoveringCIJobs({
			...vet,
			checkoutRemote: "github.com/acme/widgets",
			checkoutWorkflows: { [file]: removed },
		});
		expect(here.jobs).toEqual([]);

		// A push to main alone runs after the change lands.
		expect(
			(await ci.findCoveringCIJobs({ ...vet, checkoutWorkflows: { [file]: BUILD_YML } })).jobs,
		).toEqual([]);

		await ci.updateCIWebhook({ id: hook.webhook!.id, active: false });
		expect((await ci.findCoveringCIJobs(vet)).jobs).toEqual([]);
		await ci.updateCIWebhook({ id: hook.webhook!.id, active: true });

		await ci.registerCIWorkflow({ name: "build", project, workflowYaml: prYaml, paused: true });
		expect((await ci.findCoveringCIJobs(vet)).jobs).toEqual([]);

		await expect(ci.findCoveringCIJobs({ project, args: [] })).rejects.toThrow(/no command/);
	});
});
