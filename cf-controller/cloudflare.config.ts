import { bindings, defineConfig, exports, triggers } from "cf/config";
import { GC_BUCKET_NAME, GC_QUEUE_NAME, GC_SCHEDULE } from "./src/gc-schedule.ts";
import * as entrypoint from "./src/index.ts" with { type: "cf-worker" };

export default defineConfig({
	worker: {
		name: "hotbed-controller",
		domains: ["hotbed.semistrict.com"],
		workersDev: true,
		compatibilityDate: "2026-11-19",
		compatibilityFlags: ["nodejs_compat"],
		entrypoint,
		// The bucket collector's passes (src/collector.ts) take up to minutes of CPU a cell.
		limits: { cpuMs: 300_000 },
		triggers: [
			triggers.scheduled({ schedule: GC_SCHEDULE }),
			triggers.queue({ name: GC_QUEUE_NAME, maxBatchSize: 1, maxConcurrency: 16, maxRetries: 3 }),
		],
		exports: {
			ControllerDO: exports.durableObject({ storage: "sqlite" }),
			TenantRegistryDO: exports.durableObject({ storage: "sqlite" }),
			CommandDO: exports.durableObject({ storage: "sqlite" }),
			WorkerDO: exports.durableObject({ storage: "sqlite" }),
			WorkerTunnelDO: exports.durableObject({ storage: "sqlite" }),
			AdminAgentDO: exports.durableObject({ state: "deleted" }),
		},
		env: {
			CONTROLLER: bindings.durableObject({
				worker: "hotbed-controller",
				exportName: "ControllerDO",
			}),
			TENANT_REGISTRY: bindings.durableObject({
				worker: "hotbed-controller",
				exportName: "TenantRegistryDO",
			}),
			COMMAND: bindings.durableObject({
				worker: "hotbed-controller",
				exportName: "CommandDO",
			}),
			WORKER: bindings.durableObject({
				worker: "hotbed-controller",
				exportName: "WorkerDO",
			}),
			WORKER_TUNNEL: bindings.durableObject({
				worker: "hotbed-controller",
				exportName: "WorkerTunnelDO",
			}),
			ASSETS: bindings.assets(),
			OWNER_TOKEN: bindings.secret(),
			JOIN_TOKEN: bindings.secret(),
			GITHUB_TOKEN: bindings.secret(),
			// The bucket collector's (src/collector.ts).
			GC_BUCKET: bindings.r2({ name: GC_BUCKET_NAME }),
			GC_QUEUE: bindings.queue({ name: GC_QUEUE_NAME }),
			// WorkOS Google-only auth (multi-organization, multi-user auth; one ControllerDO per org):
			//   Configure Worker secrets (injected onto env automatically):
			//     WORKOS_CLIENT_ID, WORKOS_API_KEY, WORKOS_COOKIE_PASSWORD (optional), DEFAULT_ORG_ID (optional)
			//   GoogleOAuth redirects straight to Google; non-Google authentication methods are rejected.
			WORKOS_AUTH_PROVIDER: bindings.text("GoogleOAuth"),
			// Initial sign-up code seeded once into the default ControllerDO for new accounts after Google auth.
			INITIAL_SIGNUP_CODE: bindings.text("LC2026051"),
			CLUSTER_OWNER: bindings.text("ramon@echophase.com"),
			CONTROLLER_NAME: bindings.text("cloudflare-do"),
			// Build & managed artifact bucket (served via /builds/ and /artifacts/ without GitHub).
			BUILDS_BUCKET: bindings.r2({ name: "hotbed-builds" }),
			// Optional GitHub repo fallback for releases not published directly to BUILDS_BUCKET.
			UPDATES_REPO: bindings.text(""),
			// Optional Cloudflare Access vars:
			//   CF_ACCESS_AUD, CF_ACCESS_TEAM_DOMAIN
		},
		assets: {
			runWorkerFirst: true,
		},
		observability: {
			enabled: true,
			// Every invocation's log, its outcome and any exception, kept whole.
			logs: {
				enabled: true,
				headSamplingRate: 1,
			},
			// Traces carry a span per SQLite statement and RPC: kept for one
			// request in ten, they still show where time and rows go (scale
			// counts by ten), without being nearly all of the ingestion bill.
			traces: {
				enabled: true,
				headSamplingRate: 0.1,
			},
		},
	},
});
