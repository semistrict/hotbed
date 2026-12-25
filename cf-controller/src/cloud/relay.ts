// The way to a provider that refuses the controller's own network
// (Cloudflare's), as Vultr does: through an online worker
// (WorkspaceService.RelayCloudRequest, internal/worker/cloud_relay.go).
import { create } from "@bufbuild/protobuf";
import type { ControllerContext } from "../context.ts";
import { ErrorCode, fromWorkerError, hotbedError } from "../errors.ts";
import {
	RelayCloudRequestRequestSchema,
	RelayCloudRequestResponseSchema,
} from "../gen/hotbed/v1/hotbed_pb.ts";
import type { CloudFetch } from "./provider.ts";

/** How long a call relayed through a worker may take (the worker's own limit is 60s). */
const RELAY_TIMEOUT_MS = 90_000;

/** Error message thrown by workerRelay when no non-cloud worker tunnel is connected yet. */
export const NO_RELAY_WORKER_MSG =
	"no worker is online to reach Vultr through: Vultr refuses the controller's own network (Cloudflare)";

const relayTextEncoder = new TextEncoder();
const relayTextDecoder = new TextDecoder();

/**
 * A CloudFetch through an online worker that is no cloud node: Vultr
 * refuses the controller's own network (Cloudflare's). The worker sees the
 * call, the API key in it too, so a rented cloud node never relays one.
 * Prefers non-draining workers and fails over across online non-cloud relays
 * on WorkerUnreachable for safe idempotent methods (GET/HEAD/OPTIONS) so a
 * single worker restarting during a rolling upgrade does not break polls.
 */
export function workerRelay(ctrl: ControllerContext): CloudFetch {
	return async (method, url, headers, body) => {
		const cloudNodeIds = new Set(
			ctrl.store.cloud
				.list()
				.map((n) => n.nodeId)
				.filter(Boolean),
		);
		const relays = ctrl.store.fleet
			.list()
			.map((r) => ctrl.withOnline(r.node))
			.filter((n) => n.online && !cloudNodeIds.has(n.id) && ctrl.tunnel.isConnected(n.id))
			.sort(
				(a, b) =>
					Number(Boolean(a.draining)) - Number(Boolean(b.draining)) ||
					a.hostname.localeCompare(b.hostname),
			);
		if (relays.length === 0) {
			throw hotbedError(ErrorCode.ProviderFailed, NO_RELAY_WORKER_MSG, {
				retryable: true,
			}).withSuggestion("start a worker that is no cloud node (hotbed nodes), then try again");
		}
		const upperMethod = method.toUpperCase();
		const safeToFailover =
			upperMethod === "GET" || upperMethod === "HEAD" || upperMethod === "OPTIONS";
		const encodedBody = body === undefined ? new Uint8Array() : relayTextEncoder.encode(body);
		const candidates = safeToFailover ? relays : [relays[0]];
		let lastErr: unknown;
		for (const relay of candidates) {
			for (let attempt = 0; attempt < 2; attempt++) {
				try {
					const res = await ctrl.tunnel.callUnary(
						relay.id,
						relay.hostname,
						"/hotbed.v1.WorkspaceService/RelayCloudRequest",
						RelayCloudRequestRequestSchema,
						create(RelayCloudRequestRequestSchema, {
							method,
							url,
							headers,
							body: encodedBody,
						}),
						RelayCloudRequestResponseSchema,
						RELAY_TIMEOUT_MS,
					);
					return { status: res.status, text: relayTextDecoder.decode(res.body) };
				} catch (err) {
					const he = fromWorkerError(relay.hostname, err);
					lastErr = he;
					if (he.code !== ErrorCode.WorkerUnreachable) {
						throw err;
					}
					// If the relay's tunnel was replaced mid-GET ("<host> reconnected"),
					// retry once on the fresh tunnel if it is already connected again
					// before failing over or giving up.
					if (
						safeToFailover &&
						attempt === 0 &&
						he.message.includes("reconnected") &&
						ctrl.tunnel.isConnected(relay.id)
					) {
						continue;
					}
					break;
				}
			}
		}
		throw lastErr;
	};
}
