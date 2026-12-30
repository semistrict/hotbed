import { DurableObject } from "cloudflare:workers";
import { fromBinary, toBinary, type DescMessage, type MessageShape } from "@bufbuild/protobuf";
import type { ControllerEnv } from "./controller-do.ts";
import { ErrorCode, fromUnknownError, HotbedError, hotbedError } from "./errors.ts";
import { randomHex } from "./ids.ts";
import {
	abortError,
	DEFAULT_RECONNECT_WAIT_MS,
	encodeTunnelFrame,
	TUNNEL_FRAME_ERROR,
	TUNNEL_FRAME_HEADERS,
	TUNNEL_FRAME_MSG,
	TunnelFrameDecoder,
	WorkerTunnelHub,
	type WorkerSocketAttachment,
	type WorkerTunnel,
} from "./tunnel.ts";

const TEXT_DECODER = new TextDecoder();

export const INTERNAL_TUNNEL_AUTHORIZED_HEADER = "X-Hotbed-Internal-Tunnel-Authorized";
export const INTERNAL_TUNNEL_NODE_ID_HEADER = "X-Hotbed-Internal-Tunnel-Node-Id";
export const INTERNAL_TUNNEL_HOST_HEADER = "X-Hotbed-Internal-Tunnel-Host";
export const INTERNAL_TUNNEL_CONTROLLER_DO_HEADER = "X-Hotbed-Internal-Tunnel-Controller-DO";
export const INTERNAL_TUNNEL_CONNECTED_AT_HEADER = "X-Hotbed-Internal-Tunnel-Connected-At";
export const INTERNAL_TUNNEL_RECONNECT_WAIT_MS_HEADER =
	"X-Hotbed-Internal-Tunnel-Reconnect-Wait-Ms";

/**
 * Deterministic Durable Object name for a worker's dedicated WebSocket tunnel
 * and `/proxy` / `/ws/pipe` relay, scoped by clusterId so orgs never collide.
 */
export function workerTunnelDoName(clusterId: string, nodeId: string): string {
	return `tunnel:${clusterId}:${nodeId}`;
}

export interface TunnelRpcErrorDTO {
	ok: false;
	code: string;
	message: string;
	suggestion?: string;
	retryable?: boolean;
	noActiveTunnel?: boolean;
}

export type TunnelRpcUnaryResult =
	| { ok: true; body: Uint8Array; connId?: string }
	| TunnelRpcErrorDTO;

export type TunnelRpcStreamStartResult =
	| { ok: true; stream: ReadableStream<Uint8Array>; connId?: string }
	| TunnelRpcErrorDTO;

function serializeTunnelError(err: unknown): TunnelRpcErrorDTO {
	const he = fromUnknownError(err);
	return {
		ok: false,
		code: he.code,
		message: he.message,
		suggestion: he.suggestion || undefined,
		retryable: he.retryable || undefined,
		noActiveTunnel: he.message.includes("has no active controller WebSocket tunnel") || undefined,
	};
}

function deserializeTunnelError(dto: TunnelRpcErrorDTO): HotbedError {
	return new HotbedError(
		(dto.code as HotbedError["code"]) || ErrorCode.Internal,
		dto.message || "worker RPC failed",
		{
			suggestion: dto.suggestion ?? "",
			retryable: Boolean(dto.retryable),
		},
	);
}

/**
 * WorkerTunnelDO catches every worker/tunnel error inside rpcUnary,
 * rpcServerStream, and rpcClientStream and returns a serialized
 * TunnelRpcErrorDTO. Anything that rejects the DO RPC call itself (or errors
 * the response stream without a TUNNEL_FRAME_ERROR) is a Cloudflare DO
 * transport/lifecycle failure (e.g. deploy reset or eviction), so surface it as
 * retryable WorkerUnreachable instead of a permanent 500 Internal error.
 */
function wrapTunnelDoTransportError(host: string, procedure: string, err: unknown): HotbedError {
	if (err instanceof HotbedError) return err;
	const msg = err instanceof Error ? err.message : String(err);
	return hotbedError(
		ErrorCode.WorkerUnreachable,
		`${host}: ${procedure} tunnel interrupted: ${msg}`,
		{ retryable: true },
	);
}

function parseOptionalReconnectWaitMs(request: Request): number | undefined {
	const raw = request.headers.get(INTERNAL_TUNNEL_RECONNECT_WAIT_MS_HEADER);
	if (raw === null || raw === "") return undefined;
	const n = Number(raw);
	return Number.isFinite(n) && n >= 0 ? n : undefined;
}

/**
 * Lightweight, zero-SQLite, per-org per-worker Durable Object that owns a single
 * worker's `/ws/worker` WebSocket tunnel and serves `/proxy/<wsId>/<port>` (HTTP
 * and WebSocket) plus `/ws/pipe` directly from the edge without touching
 * ControllerDO's event loop, SQLite storage, alarms, or WorkerDO's telemetry queries.
 */
export class WorkerTunnelDO extends DurableObject<ControllerEnv> {
	private readonly hub: WorkerTunnelHub;

	constructor(ctx: DurableObjectState, env: ControllerEnv) {
		super(ctx, env);
		this.hub = new WorkerTunnelHub(ctx);
	}

	override webSocketMessage(ws: WebSocket, message: string | ArrayBuffer): void {
		this.hub.handleMessage(ws, message);
	}

	override async webSocketClose(
		ws: WebSocket,
		code: number,
		reason: string,
		_wasClean: boolean,
	): Promise<void> {
		const meta = ws.deserializeAttachment() as WorkerSocketAttachment | null;
		this.hub.handleClose(ws, code, reason);
		await this.notifyDisconnectedIfNoneOpen(meta, ws);
	}

	override async webSocketError(ws: WebSocket, error: unknown): Promise<void> {
		const msg = error instanceof Error ? error.message : String(error);
		const meta = ws.deserializeAttachment() as WorkerSocketAttachment | null;
		this.hub.handleClose(ws, 1011, msg);
		await this.notifyDisconnectedIfNoneOpen(meta, ws);
	}

	private async notifyDisconnectedIfNoneOpen(
		meta: WorkerSocketAttachment | null,
		closedWs: WebSocket,
	): Promise<void> {
		if (!meta?.nodeId || !meta.controllerDoName || !meta.connId) return;
		if (this.hub.hasOtherOpenSocket(meta.nodeId, closedWs)) return;
		try {
			await this.env.CONTROLLER.getByName(meta.controllerDoName).reportTunnelDisconnected(
				meta.nodeId,
				meta.connId,
			);
		} catch {
			// Best-effort notification; ControllerDO also reconciles stale entries.
		}
	}

	/**
	 * Cloudflare Workers requires WebSocket upgrade responses (101 with webSocket)
	 * to return from DO `fetch()`. Standard HTTP proxy requests use the typed
	 * Workers RPC method `handleProxyHttpRequest()`.
	 */
	override async fetch(request: Request): Promise<Response> {
		if (request.headers.get(INTERNAL_TUNNEL_AUTHORIZED_HEADER) !== "1") {
			return Response.json(
				{ code: ErrorCode.NotAuthorized, message: "direct WorkerTunnelDO access is not allowed" },
				{ status: 403 },
			);
		}
		const url = new URL(request.url);
		const path = url.pathname;
		const isWs = (request.headers.get("Upgrade") ?? "").toLowerCase() === "websocket";
		if (!isWs) {
			return new Response("Use typed Workers RPC methods on WorkerTunnelDO", { status: 405 });
		}

		const nodeId = (request.headers.get(INTERNAL_TUNNEL_NODE_ID_HEADER) ?? "").trim();
		const host = (request.headers.get(INTERNAL_TUNNEL_HOST_HEADER) ?? "").trim() || nodeId;
		if (!nodeId) {
			return Response.json(
				{ code: ErrorCode.InvalidArgs, message: "missing internal tunnel nodeId" },
				{ status: 400 },
			);
		}

		if (path === "/ws/worker") {
			const controllerDoName = (
				request.headers.get(INTERNAL_TUNNEL_CONTROLLER_DO_HEADER) ?? ""
			).trim();
			const connectedAtRaw = Number(request.headers.get(INTERNAL_TUNNEL_CONNECTED_AT_HEADER) ?? "");
			const connectedAt =
				Number.isFinite(connectedAtRaw) && connectedAtRaw > 0 ? connectedAtRaw : Date.now();
			const tunnelCaps = (request.headers.get("X-Hotbed-Tunnel-Caps") ?? "")
				.split(",")
				.map((s) => s.trim())
				.filter(Boolean);
			const tunnelPing = tunnelCaps.includes("tunnel-ping");
			const connId = randomHex(8);
			const pair = new WebSocketPair();
			this.hub.accept(pair[1], {
				nodeId,
				hostname: host,
				connectedAt,
				connId,
				controllerDoName: controllerDoName || undefined,
				tunnelPing: tunnelPing || undefined,
			});
			if (controllerDoName) {
				try {
					await this.env.CONTROLLER.getByName(controllerDoName).reportTunnelConnected(
						nodeId,
						connId,
					);
				} catch {
					try {
						pair[1].close(1011, "failed to register tunnel with controller");
					} catch {
						// ignore
					}
					return Response.json(
						{
							code: ErrorCode.ControllerUnreachable,
							message: "failed to register worker tunnel with controller",
							retryable: true,
						},
						{ status: 503 },
					);
				}
			}
			return new Response(null, { status: 101, webSocket: pair[0] });
		}

		const reconnectWaitMs = parseOptionalReconnectWaitMs(request);
		if (path.startsWith("/proxy/")) {
			return this.hub.serveProxy(
				request,
				url,
				{
					authorize: async () => null,
					locate: () => ({ nodeId, host, supportsHttpProxy: true }),
				},
				reconnectWaitMs,
			);
		}

		if (path === "/ws/pipe") {
			return this.hub.servePipe(
				request,
				url,
				{
					authorize: async () => null,
					locate: () => ({ nodeId, host }),
				},
				reconnectWaitMs,
			);
		}

		return new Response("Not Found", { status: 404 });
	}

	/** Serves standard (non-WebSocket) `/proxy/<wsId>/<port>/*` HTTP requests via typed Workers RPC. */
	async handleProxyHttpRequest(request: Request): Promise<Response> {
		if (request.headers.get(INTERNAL_TUNNEL_AUTHORIZED_HEADER) !== "1") {
			return Response.json(
				{ code: ErrorCode.NotAuthorized, message: "direct WorkerTunnelDO access is not allowed" },
				{ status: 403 },
			);
		}
		const url = new URL(request.url);
		if (!url.pathname.startsWith("/proxy/")) {
			return new Response("Not Found", { status: 404 });
		}
		const nodeId = (request.headers.get(INTERNAL_TUNNEL_NODE_ID_HEADER) ?? "").trim();
		const host = (request.headers.get(INTERNAL_TUNNEL_HOST_HEADER) ?? "").trim() || nodeId;
		if (!nodeId) {
			return Response.json(
				{ code: ErrorCode.InvalidArgs, message: "missing internal tunnel nodeId" },
				{ status: 400 },
			);
		}
		const reconnectWaitMs = parseOptionalReconnectWaitMs(request);
		return this.hub.serveProxy(
			request,
			url,
			{
				authorize: async () => null,
				locate: () => ({ nodeId, host, supportsHttpProxy: true }),
			},
			reconnectWaitMs,
		);
	}

	// ---- Typed Workers RPC methods called by ControllerDO -------------------

	getConnectionState(nodeId: string): { connected: boolean; connId: string } {
		return this.hub.activeConnection(nodeId);
	}

	async rpcUnary(params: {
		id: string;
		nodeId: string;
		host: string;
		procedure: string;
		body: Uint8Array;
		timeoutMs: number;
		reconnectWaitMs: number;
	}): Promise<TunnelRpcUnaryResult> {
		try {
			const body = await this.hub.callUnaryRaw(params);
			const connId = this.hub.activeConnection(params.nodeId).connId || undefined;
			return { ok: true, body, connId };
		} catch (err) {
			return serializeTunnelError(err);
		}
	}

	async rpcServerStream(params: {
		id: string;
		nodeId: string;
		host: string;
		procedure: string;
		body: Uint8Array;
		reconnectWaitMs: number;
	}): Promise<TunnelRpcStreamStartResult> {
		try {
			const stream = await this.hub.openServerStreamRaw(params);
			const connId = this.hub.activeConnection(params.nodeId).connId || undefined;
			return { ok: true, stream, connId };
		} catch (err) {
			return serializeTunnelError(err);
		}
	}

	async rpcClientStream(params: {
		id: string;
		nodeId: string;
		host: string;
		procedure: string;
		stream: ReadableStream<Uint8Array>;
		timeoutMs: number;
		reconnectWaitMs: number;
	}): Promise<TunnelRpcUnaryResult> {
		try {
			const body = await this.hub.callClientStreamRaw(params);
			const connId = this.hub.activeConnection(params.nodeId).connId || undefined;
			return { ok: true, body, connId };
		} catch (err) {
			return serializeTunnelError(err);
		}
	}

	rpcCancel(id: string): void {
		this.hub.cancelCall(id);
	}
}

export interface TunnelPresenceRegistry {
	isConnected(nodeId: string): boolean;
	connIdOf?(nodeId: string): string | undefined;
	connectedNodeIds(): Set<string>;
	markDisconnected(nodeId: string, connId?: string): void;
	markConnected(nodeId: string, connId: string): void;
}

/**
 * Typed client used by ControllerDO services to dispatch reverse-RPCs to each
 * worker's dedicated `WorkerTunnelDO` via Cloudflare Workers RPC.
 *
 * Always creates a fresh stub per RPC call and never caches in-flight Promises.
 */
export class WorkerTunnelClient implements WorkerTunnel {
	private readonly ns: DurableObjectNamespace<WorkerTunnelDO>;
	private readonly clusterId: string;
	private readonly presence: TunnelPresenceRegistry;
	private readonly waitUntil: (p: Promise<unknown>) => void;
	private readonly reconciling = new Map<string, Promise<void>>();
	reconnectWaitMs: number;

	constructor(opts: {
		ns: DurableObjectNamespace<WorkerTunnelDO>;
		clusterId: string;
		presence: TunnelPresenceRegistry;
		waitUntil: (p: Promise<unknown>) => void;
		reconnectWaitMs?: number;
	}) {
		this.ns = opts.ns;
		this.clusterId = opts.clusterId;
		this.presence = opts.presence;
		this.waitUntil = opts.waitUntil;
		this.reconnectWaitMs = opts.reconnectWaitMs ?? DEFAULT_RECONNECT_WAIT_MS;
	}

	private stub(nodeId: string): DurableObjectStub<WorkerTunnelDO> {
		return this.ns.getByName(workerTunnelDoName(this.clusterId, nodeId));
	}

	isConnected(nodeId: string): boolean {
		return this.presence.isConnected(nodeId);
	}

	connectedNodeIds(): Set<string> {
		return this.presence.connectedNodeIds();
	}

	private markDisconnectedIfUnchanged(nodeId: string, beforeConnId: string | undefined): void {
		if (this.presence.connIdOf) {
			// Only clear the connection that was active when this RPC started so a
			// stale noActiveTunnel error can never erase a newer live WebSocket.
			if (beforeConnId !== undefined) {
				this.presence.markDisconnected(nodeId, beforeConnId);
			}
			return;
		}
		this.presence.markDisconnected(nodeId);
	}

	private markConnectedIfKnown(nodeId: string, connId: string | undefined): void {
		if (connId && !this.presence.isConnected(nodeId)) {
			this.presence.markConnected(nodeId, connId);
		}
	}

	/** Probes nodeId's WorkerTunnelDO to reconcile ControllerDO's cached tunnel presence. */
	reconcileNode(nodeId: string): Promise<void> {
		const existing = this.reconciling.get(nodeId);
		if (existing) return existing;
		const beforeConnId = this.presence.connIdOf?.(nodeId);
		let p!: Promise<void>;
		p = (async () => {
			try {
				const st = await this.stub(nodeId).getConnectionState(nodeId);
				if (st.connected && st.connId) {
					this.presence.markConnected(nodeId, st.connId);
				} else if (!st.connected) {
					this.markDisconnectedIfUnchanged(nodeId, beforeConnId);
				}
			} catch {
				// Transient DO error; keep current state until next probe or disconnect.
			} finally {
				if (this.reconciling.get(nodeId) === p) {
					this.reconciling.delete(nodeId);
				}
			}
		})();
		this.reconciling.set(nodeId, p);
		return p;
	}

	/** Reconciles ControllerDO's cached connected-worker set against each WorkerTunnelDO. */
	async reconcileConnected(extraNodeIds?: Iterable<string>): Promise<void> {
		const idSet = this.presence.connectedNodeIds();
		if (extraNodeIds) {
			for (const id of extraNodeIds) {
				if (id) idSet.add(id);
			}
		}
		if (idSet.size === 0) return;
		await Promise.all([...idSet].map((nodeId) => this.reconcileNode(nodeId)));
	}

	private fireCancel(nodeId: string, id: string): void {
		this.waitUntil(
			Promise.resolve()
				.then(() => this.stub(nodeId).rpcCancel(id))
				.catch(() => {}),
		);
	}

	async callUnary<Req extends DescMessage, Res extends DescMessage>(
		nodeId: string,
		host: string,
		procedure: string,
		reqSchema: Req,
		reqMsg: MessageShape<Req>,
		resSchema: Res,
		timeoutMs = 30_000,
		signal?: AbortSignal,
	): Promise<MessageShape<Res>> {
		if (signal?.aborted) {
			throw abortError(host, procedure, signal);
		}
		const id = randomHex(8);
		const reqBytes = toBinary(reqSchema, reqMsg);
		const beforeConnId = this.presence.connIdOf?.(nodeId);

		let res: TunnelRpcUnaryResult;
		try {
			const rpcPromise = this.stub(nodeId).rpcUnary({
				id,
				nodeId,
				host,
				procedure,
				body: reqBytes,
				timeoutMs,
				reconnectWaitMs: this.reconnectWaitMs,
			});

			if (signal) {
				res = await new Promise<TunnelRpcUnaryResult>((resolve, reject) => {
					const onAbort = () => {
						this.fireCancel(nodeId, id);
						reject(abortError(host, procedure, signal));
					};
					signal.addEventListener("abort", onAbort, { once: true });
					rpcPromise.then(
						(val) => {
							signal.removeEventListener("abort", onAbort);
							resolve(val);
						},
						(err) => {
							signal.removeEventListener("abort", onAbort);
							reject(wrapTunnelDoTransportError(host, procedure, err));
						},
					);
				});
			} else {
				res = await rpcPromise;
			}
		} catch (err) {
			throw wrapTunnelDoTransportError(host, procedure, err);
		}

		if (!res.ok) {
			if (res.noActiveTunnel) {
				this.markDisconnectedIfUnchanged(nodeId, beforeConnId);
			}
			throw deserializeTunnelError(res);
		}
		this.markConnectedIfKnown(nodeId, res.connId);
		return fromBinary(resSchema, res.body);
	}

	async *callServerStream<Req extends DescMessage, Res extends DescMessage>(
		nodeId: string,
		host: string,
		procedure: string,
		reqSchema: Req,
		reqMsg: MessageShape<Req>,
		resSchema: Res,
		signal?: AbortSignal,
		onHeaders?: (headers: Record<string, string>) => void,
	): AsyncGenerator<MessageShape<Res>> {
		if (signal?.aborted) return;
		const id = randomHex(8);
		const reqBytes = toBinary(reqSchema, reqMsg);
		const beforeConnId = this.presence.connIdOf?.(nodeId);
		let start: TunnelRpcStreamStartResult;
		try {
			start = await this.stub(nodeId).rpcServerStream({
				id,
				nodeId,
				host,
				procedure,
				body: reqBytes,
				reconnectWaitMs: this.reconnectWaitMs,
			});
		} catch (err) {
			throw wrapTunnelDoTransportError(host, procedure, err);
		}
		if (!start.ok) {
			if (start.noActiveTunnel) {
				this.markDisconnectedIfUnchanged(nodeId, beforeConnId);
			}
			throw deserializeTunnelError(start);
		}
		this.markConnectedIfKnown(nodeId, start.connId);
		if (signal?.aborted) {
			try {
				await start.stream.cancel();
			} catch {
				// ignore
			}
			this.fireCancel(nodeId, id);
			return;
		}

		const reader = start.stream.getReader();
		let aborted = false;
		let finishedCleanly = false;
		const onAbort = () => {
			aborted = true;
			void reader.cancel().catch(() => {});
			this.fireCancel(nodeId, id);
		};
		signal?.addEventListener("abort", onAbort, { once: true });

		const decoder = new TunnelFrameDecoder();
		try {
			while (!aborted) {
				let frame = decoder.nextFrame();
				while (frame !== null) {
					const { tag, payload } = frame;
					if (tag === TUNNEL_FRAME_HEADERS) {
						if (onHeaders) {
							try {
								onHeaders(JSON.parse(TEXT_DECODER.decode(payload)) as Record<string, string>);
							} catch {
								// ignore malformed header frame
							}
						}
					} else if (tag === TUNNEL_FRAME_MSG) {
						yield fromBinary(resSchema, payload);
					} else if (tag === TUNNEL_FRAME_ERROR) {
						finishedCleanly = true;
						const errDto = JSON.parse(TEXT_DECODER.decode(payload)) as TunnelRpcErrorDTO;
						throw deserializeTunnelError(errDto);
					}
					if (aborted) return;
					frame = decoder.nextFrame();
				}
				if (aborted) return;
				let readResult: ReadableStreamReadResult<Uint8Array>;
				try {
					readResult = await reader.read();
				} catch (err) {
					if (aborted) return;
					throw wrapTunnelDoTransportError(host, procedure, err);
				}
				const { done, value } = readResult;
				if (done) {
					finishedCleanly = true;
					return;
				}
				if (value && value.byteLength > 0) {
					decoder.push(value);
				}
			}
		} finally {
			signal?.removeEventListener("abort", onAbort);
			if (!finishedCleanly && !aborted) {
				try {
					await reader.cancel();
				} catch {
					// ignore
				}
				this.fireCancel(nodeId, id);
			}
			try {
				reader.releaseLock();
			} catch {
				// ignore
			}
		}
	}

	async callClientStream<Req extends DescMessage, Res extends DescMessage>(
		nodeId: string,
		host: string,
		procedure: string,
		reqSchema: Req,
		reqs: AsyncIterable<MessageShape<Req>>,
		resSchema: Res,
		timeoutMs: number,
		signal?: AbortSignal,
	): Promise<MessageShape<Res>> {
		if (signal?.aborted) {
			throw abortError(host, procedure, signal);
		}
		const id = randomHex(8);
		const beforeConnId = this.presence.connIdOf?.(nodeId);
		const iterator = reqs[Symbol.asyncIterator]();
		let reqStreamErr: unknown = null;
		const closeIterator = () => {
			if (typeof iterator.return === "function") {
				try {
					void Promise.resolve(iterator.return()).catch(() => {});
				} catch {
					// ignore
				}
			}
		};
		const reqStream = new ReadableStream<Uint8Array>({
			async pull(controller) {
				if (signal?.aborted) {
					closeIterator();
					controller.close();
					return;
				}
				try {
					const next = await iterator.next();
					if (next.done || signal?.aborted) {
						if (signal?.aborted) closeIterator();
						controller.close();
						return;
					}
					controller.enqueue(encodeTunnelFrame(TUNNEL_FRAME_MSG, toBinary(reqSchema, next.value)));
				} catch (err) {
					reqStreamErr = err;
					controller.error(err);
				}
			},
			async cancel() {
				closeIterator();
			},
		});

		let res: TunnelRpcUnaryResult;
		try {
			const rpcPromise = this.stub(nodeId).rpcClientStream({
				id,
				nodeId,
				host,
				procedure,
				stream: reqStream,
				timeoutMs,
				reconnectWaitMs: this.reconnectWaitMs,
			});

			if (signal) {
				res = await new Promise<TunnelRpcUnaryResult>((resolve, reject) => {
					const onAbort = () => {
						this.fireCancel(nodeId, id);
						closeIterator();
						void reqStream.cancel().catch(() => {});
						reject(abortError(host, procedure, signal));
					};
					signal.addEventListener("abort", onAbort, { once: true });
					rpcPromise.then(
						(val) => {
							signal.removeEventListener("abort", onAbort);
							resolve(val);
						},
						(err) => {
							signal.removeEventListener("abort", onAbort);
							reject(err);
						},
					);
				});
			} else {
				res = await rpcPromise;
			}
		} catch (err) {
			if (reqStreamErr !== null) throw reqStreamErr;
			throw wrapTunnelDoTransportError(host, procedure, err);
		}

		if (!res.ok) {
			if (res.noActiveTunnel) {
				this.markDisconnectedIfUnchanged(nodeId, beforeConnId);
			}
			throw deserializeTunnelError(res);
		}
		this.markConnectedIfKnown(nodeId, res.connId);
		return fromBinary(resSchema, res.body);
	}
}
