import { cloudflareTest } from "@cloudflare/vitest-plugin";
import { defineConfig } from "vite-plus";

function sqlRawPlugin() {
	return {
		name: "drizzle-sql-raw",
		transform(code: string, id: string) {
			if (id.endsWith(".sql")) {
				return {
					code: `export default ${JSON.stringify(code)};`,
					map: null,
				};
			}
			return null;
		},
	};
}

export default defineConfig({
	test: {
		// Each Vitest worker boots its own workerd/Miniflare instance and runs
		// SQLite DO migrations; unbounded worker counts on high-core hosts
		// (16-48 CPUs) spawn 30-45 workerd processes at once and thrash CPU/I/O
		// past the 5s default test timeout (board #14582).
		maxWorkers: 2,
		// Workerd/Miniflare DO+WebSocket tests take ~2.5-3.1s on an idle host and
		// can exceed Vitest's 5s default under shared VM CPU contention.
		testTimeout: 15_000,
	},
	define: {
		__HOTBED_BUILD_NUMBER__: JSON.stringify(0),
		__HOTBED_GIT_COMMIT__: JSON.stringify(""),
		__HOTBED_BUILD_SHA256SUMS__: JSON.stringify(""),
	},
	plugins: [
		sqlRawPlugin(),
		cloudflareTest({
			config: true,
			remoteBindings: false,
			miniflare: {
				bindings: {
					OWNER_TOKEN: "test-owner-secret",
					JOIN_TOKEN: "test-join-secret",
					GITHUB_TOKEN: "",
					BOUNCER_ORIGIN_SEED: "",
					// ControllerDOs read the aliases too (test/bouncer.test.ts's move from a legacy ID);
					// the edge's come from each test's env.
					ORG_ID_ALIASES: "org_legacy=org_moved",
					CI_ARTIFACT_SECRET: "",
					CLUSTER_OWNER: "ramon",
					UPDATES_REPO: "",
					ALLOW_LOCAL_REPOS: "1",
				},
			},
		}),
	],
});
