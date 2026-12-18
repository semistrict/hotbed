import { describe, expect, it } from "vite-plus/test";
import { evalJobIf, type JobIfContext } from "../src/ci-expr.ts";

function makeCtx(overrides: Partial<JobIfContext> = {}): JobIfContext {
	return {
		github: {
			event_name: "pull_request",
			ref: "refs/heads/main",
			ref_name: "main",
			sha: "0123456789abcdef0123456789abcdef01234567",
			actor: "ramon",
			repository: "echophase/cladefs",
			workflow: "CI",
		},
		needs: {
			changes: {
				result: "success",
				outputs: {
					run_soak: "false",
					run_object_stores: "false",
					has_linux: "true",
				},
			},
		},
		matrix: { os: "ubuntu-latest", arch: "amd64" },
		env: { DEPLOY_ENV: "staging" },
		inputs: {},
		upstreamFailed: false,
		upstreamCancelled: false,
		upstreamSkipped: false,
		...overrides,
	};
}

describe("evalJobIf", () => {
	it("evaluates needs.outputs comparisons with and without ${{ }} wrapper", () => {
		const ctx = makeCtx();
		expect(evalJobIf("needs.changes.outputs.run_soak == 'true'", ctx)).toBe(false);
		expect(evalJobIf("${{ needs.changes.outputs.run_soak == 'true' }}", ctx)).toBe(false);
		expect(evalJobIf("needs.changes.outputs.has_linux == 'true'", ctx)).toBe(true);
		expect(evalJobIf("needs.changes.outputs.run_soak != 'true'", ctx)).toBe(true);
	});

	it("supports logical operators, negation, and string functions", () => {
		const ctx = makeCtx();
		expect(
			evalJobIf(
				"needs.changes.outputs.has_linux == 'true' && needs.changes.outputs.run_soak == 'false'",
				ctx,
			),
		).toBe(true);
		expect(
			evalJobIf("needs.changes.outputs.run_soak == 'true' || github.event_name == 'schedule'", ctx),
		).toBe(false);
		expect(evalJobIf("startsWith(github.ref, 'refs/heads/')", ctx)).toBe(true);
		expect(evalJobIf("endsWith(github.repository, '/cladefs')", ctx)).toBe(true);
		expect(evalJobIf("contains(github.repository, 'CLADEFS')", ctx)).toBe(true);
		expect(evalJobIf("!(github.event_name == 'push')", ctx)).toBe(true);
	});

	it("enforces implicit success() guard when upstream failed, cancelled, or skipped", () => {
		expect(
			evalJobIf("needs.changes.outputs.has_linux == 'true'", makeCtx({ upstreamFailed: true })),
		).toBe(false);
		expect(
			evalJobIf("needs.changes.outputs.has_linux == 'true'", makeCtx({ upstreamCancelled: true })),
		).toBe(false);
		expect(
			evalJobIf("needs.changes.outputs.has_linux == 'true'", makeCtx({ upstreamSkipped: true })),
		).toBe(false);
	});

	it("honors explicit always(), failure(), cancelled(), and success() status checks", () => {
		expect(evalJobIf("always()", makeCtx({ upstreamFailed: true }))).toBe(true);
		expect(evalJobIf("failure()", makeCtx({ upstreamFailed: true }))).toBe(true);
		expect(evalJobIf("failure()", makeCtx({ upstreamSkipped: true }))).toBe(false);
		expect(evalJobIf("!failure() && !cancelled()", makeCtx({ upstreamSkipped: true }))).toBe(true);
		expect(evalJobIf("!failure() && !cancelled()", makeCtx({ upstreamFailed: true }))).toBe(false);
		expect(evalJobIf("cancelled()", makeCtx({ upstreamCancelled: true }))).toBe(true);
		expect(evalJobIf("success()", makeCtx({ upstreamSkipped: true }))).toBe(false);
		expect(
			evalJobIf(
				"always() && needs.soak.result == 'skipped'",
				makeCtx({
					upstreamSkipped: true,
					needs: { soak: { result: "skipped", outputs: {} } },
				}),
			),
		).toBe(true);
	});

	it("returns null (indeterminate) for unsupported contexts or functions so worker evaluates them", () => {
		const ctx = makeCtx();
		expect(evalJobIf("secrets.DEPLOY_TOKEN != ''", ctx)).toBeNull();
		expect(evalJobIf("vars.ENABLE_SOAK == 'true'", ctx)).toBeNull();
		expect(evalJobIf("hashFiles('**/Cargo.lock') != ''", ctx)).toBeNull();
		expect(evalJobIf("github.event.pull_request.draft == false", ctx)).toBeNull();
	});

	it("supports boolean literals from YAML if: false / if: true", () => {
		const ctx = makeCtx();
		expect(evalJobIf("false", ctx)).toBe(false);
		expect(evalJobIf("true", ctx)).toBe(true);
		expect(evalJobIf("true", makeCtx({ upstreamFailed: true }))).toBe(false);
	});

	it("evaluates typed workflow_dispatch inputs (booleans, numbers, strings) (#17510)", () => {
		const dispatchOn = makeCtx({
			github: { ...makeCtx().github, event_name: "workflow_dispatch" },
			inputs: { cladefsd: true, fuzz: false, retries: 3, scale: "smoke" },
		});
		expect(evalJobIf("github.event_name == 'schedule' || inputs.cladefsd", dispatchOn)).toBe(true);
		expect(evalJobIf("github.event_name == 'schedule' || inputs.fuzz", dispatchOn)).toBe(false);
		expect(evalJobIf("inputs.retries >= 3 && inputs.scale == 'smoke'", dispatchOn)).toBe(true);
		expect(evalJobIf("!inputs.fuzz", dispatchOn)).toBe(true);
		const scheduleCtx = makeCtx({
			github: { ...makeCtx().github, event_name: "schedule" },
			inputs: {},
		});
		expect(evalJobIf("github.event_name == 'schedule' || inputs.cladefsd", scheduleCtx)).toBe(true);
	});
});
