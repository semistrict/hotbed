import { fromBinary, toBinary, type DescMessage, type MessageShape } from "@bufbuild/protobuf";
import { Code, ConnectError } from "@connectrpc/connect";
import { stripControllerAuthCookies } from "./auth.ts";
import { ErrorCode, fromUnknownError, HotbedError, hotbedError } from "./errors.ts";
import { randomHex } from "./ids.ts";

/**
 * Why a tunnel call its caller's signal aborted ends. Its caller's own
 * deadline passing (Connect-Timeout-Ms, which aborts the handler's signal
 * with DeadlineExceeded while the caller may still be listening) is the
 * worker not answering in time, as retryable as a call's own timeout;
 * anything else is the caller gone, which nobody hears.
 */
export function abortError(
	host: string,
	procedure: string,
	signal: AbortSignal | undefined,
): HotbedError {
	const reason: unknown = signal?.reason;
	if (reason instanceof ConnectError && reason.code === Code.DeadlineExceeded) {
		return hotbedError(
			ErrorCode.WorkerUnreachable,
			`${host}: ${procedure} timed out: its caller's deadline passed first`,
			{ retryable: true },
		);
	}
	return hotbedError(ErrorCode.Internal, `${host}: ${procedure} canceled`);
}

/**
 * Attachment persisted across Durable Object WebSocket hibernation.
 */
export interface WorkerSocketAttachment {
	nodeId: string;
	hostname: string;
	connectedAt: number;
	/** Unique connection ID assigned per accepted socket to fence stale disconnect reports. */
	connId?: string;
	/** Owning ControllerDO name notified on connect/disconnect when hosted in WorkerTunnelDO. */
	controllerDoName?: string;
	/** True when the worker advertised `tunnel-ping` in X-Hotbed-Tunnel-Caps (#19082). */
	tunnelPing?: boolean;
}

/**
 * Wire protocol over the worker <-> controller WebSocket tunnel (/ws/worker).
 *
 * Controller -> Worker:
 *   { type: "rpc_req", id, procedure, body (base64 proto), stream: boolean, clientStream?: boolean, window? }
 *                                                    window: a server stream's bytes the worker may send unacknowledged
 *   { type: "rpc_ack", id, bytes }                   bytes more of a server stream's messages passed on to its caller
 *   { type: "rpc_send", id, body (base64 proto) }   one request message of a clientStream call
 *   { type: "rpc_close_send", id }                   its request messages end
 *   { type: "rpc_cancel", id }
 *   { type: "pipe_open", id, kind, workspace, port }   a client's byte stream: "ssh" (the worker's shell server) or "port"
 *   { type: "pipe_data", id, body (base64 bytes) }
 *   { type: "pipe_close", id }
 *
 * Worker -> Controller:
 *   { type: "rpc_msg", id, body (base64 proto), headers? }   headers: response headers to pass on, on a call's first message
 *   { type: "rpc_end", id }
 *   { type: "rpc_err", id, code, message, suggestion?, retryable? }
 *   { type: "pipe_opened", id }                        the worker's end of a pipe is open
 *   { type: "pipe_data", id, body (base64 bytes) }
 *   { type: "pipe_close", id, message? }                message: why it failed, if it did
 */
export type TunnelDownMessage =
	| {
			type: "rpc_req";
			id: string;
			procedure: string;
			body: string;
			stream: boolean;
			clientStream?: boolean;
			window?: number;
	  }
	| {
			type: "rpc_ack";
			id: string;
			bytes: number;
	  }
	| {
			type: "rpc_send";
			id: string;
			body: string;
	  }
	| {
			type: "rpc_close_send";
			id: string;
	  }
	| {
			type: "rpc_cancel";
			id: string;
	  }
	| {
			type: "pipe_open";
			id: string;
			kind: string;
			workspace: string;
			port: number;
	  }
	| {
			type: "pipe_data";
			id: string;
			body: string;
	  }
	| {
			type: "pipe_close";
			id: string;
	  }
	| {
			type: "http_req";
			id: string;
			workspace: string;
			port: number;
			method: string;
			path: string;
			headers?: [string, string][];
			body?: string;
			hasBody?: boolean;
			window?: number;
	  }
	| {
			type: "http_req_body";
			id: string;
			body: string;
	  }
	| {
			type: "http_req_end";
			id: string;
	  }
	| {
			type: "http_ack";
			id: string;
			bytes: number;
	  }
	| {
			type: "http_cancel";
			id: string;
	  }
	| {
			type: "ws_open";
			id: string;
			workspace: string;
			port: number;
			path: string;
			headers?: [string, string][];
			protocols?: string[];
	  }
	| {
			type: "ws_msg";
			id: string;
			binary?: boolean;
			body: string;
			more?: boolean;
	  }
	| {
			type: "ws_close";
			id: string;
			closeCode?: number;
			closeReason?: string;
	  }
	| {
			type: "tunnel_ping";
			id: string;
	  };

export type TunnelUpMessage =
	| {
			type: "rpc_msg";
			id: string;
			body: string;
			headers?: Record<string, string>;
	  }
	| {
			type: "rpc_end";
			id: string;
	  }
	| {
			type: "rpc_err";
			id: string;
			code: string;
			message: string;
			suggestion?: string;
			retryable?: boolean;
	  }
	| {
			type: "pipe_opened";
			id: string;
	  }
	| {
			type: "pipe_data";
			id: string;
			body: string;
	  }
	| {
			type: "pipe_close";
			id: string;
			message?: string;
	  }
	| {
			type: "http_res";
			id: string;
			status: number;
			headerPairs?: [string, string][];
			body?: string;
			done?: boolean;
	  }
	| {
			type: "http_res_body";
			id: string;
			body: string;
	  }
	| {
			type: "http_res_end";
			id: string;
	  }
	| {
			type: "http_err";
			id: string;
			status?: number;
			code?: string;
			message?: string;
	  }
	| {
			type: "ws_opened";
			id: string;
			protocol?: string;
			headerPairs?: [string, string][];
	  }
	| {
			type: "ws_err";
			id: string;
			status?: number;
			headerPairs?: [string, string][];
			body?: string;
			message?: string;
	  }
	| {
			type: "ws_msg";
			id: string;
			binary?: boolean;
			body: string;
			more?: boolean;
	  }
	| {
			type: "ws_close";
			id: string;
			closeCode?: number;
			closeReason?: string;
	  }
	| {
			type: "tunnel_pong";
			id: string;
	  };

/** A client's end of a pipe to a worker, as the controller relays it. */
export interface PipeHandlers {
	onOpened: () => void;
	onData: (bytes: Uint8Array) => void;
	onClose: (message: string) => void;
}

/** What ControllerDO decides for servePipe. */
export interface PipeRequestHooks {
	/** Authenticates the request; a Response refuses the pipe with it. */
	authorize(request: Request): Promise<Response | null>;
	/** The node holding workspace and its hostname; throws for one unknown or released. */
	locate(
		workspace: string,
	): { nodeId: string; host: string } | Promise<{ nodeId: string; host: string }>;
}

/** What ControllerDO decides for serveProxy (/proxy/{workspace}/{port}/*). */
export interface ProxyRequestHooks {
	/** Authenticates the request; a Response refuses the proxy with it. */
	authorize(request: Request): Promise<Response | null>;
	/**
	 * Locates workspace's worker, touches session activity, and checks whether
	 * the worker advertises the "http-proxy" capability.
	 */
	locate(
		workspace: string,
	):
		| { nodeId: string; host: string; supportsHttpProxy: boolean }
		| Promise<{ nodeId: string; host: string; supportsHttpProxy: boolean }>;
}

/** The controller's end of a pipe to a worker. */
export interface PipeEnd {
	send: (bytes: Uint8Array) => void;
	close: () => void;
}

interface PendingHttpProxy {
	nodeId: string;
	host: string;
	ws: WebSocket;
	headersSettled: boolean;
	resolveHeaders: (res: Response) => void;
	rejectHeaders: (err: Error) => void;
	timer: ReturnType<typeof setTimeout>;
	queue: ByteChunkQueue;
	done: boolean;
	error: Error | null;
	notify: (() => void) | null;
	method: string;
}

interface PendingWsProxy {
	nodeId: string;
	host: string;
	ws: WebSocket;
	opened: boolean;
	resolveOpen: (res: Response) => void;
	rejectOpen: (err: Error) => void;
	timer: ReturnType<typeof setTimeout>;
	clientServer?: WebSocket;
	accumBinary?: boolean;
	accumText?: string;
	accumBytes?: Uint8Array[];
	accumulating?: boolean;
}

const HTTP_PROXY_WINDOW_BYTES = 4 * 1024 * 1024;
const HTTP_PROXY_ACK_BYTES = 512 * 1024;
const HTTP_PROXY_CHUNK_BYTES = 256 * 1024;
const HTTP_PROXY_HEADERS_TIMEOUT_MS = 60_000;
const WS_PROXY_OPEN_TIMEOUT_MS = 15_000;
const WS_PROXY_BINARY_CHUNK_BYTES = 384 * 1024;
const WS_PROXY_TEXT_CHUNK_CHARS = 256 * 1024;

const PROXY_STRIP_REQ_HEADERS = new Set([
	"accept-encoding",
	"connection",
	"keep-alive",
	"proxy-authenticate",
	"proxy-authorization",
	"te",
	"trailer",
	"transfer-encoding",
	"upgrade",
	"x-hotbed-authorization",
	"x-hotbed-org-id",
	"x-hotbed-node-id",
	"x-hotbed-host",
]);

const PROXY_STRIP_WS_HEADERS = new Set([
	...PROXY_STRIP_REQ_HEADERS,
	"sec-websocket-key",
	"sec-websocket-version",
	"sec-websocket-extensions",
	"sec-websocket-protocol",
]);

function sanitizeProxyHeaders(request: Request, isWs: boolean): [string, string][] {
	const strip = isWs ? PROXY_STRIP_WS_HEADERS : PROXY_STRIP_REQ_HEADERS;
	// If the caller authenticated to Hotbed using X-Hotbed-Authorization, pass
	// Authorization through to the guest; otherwise strip Authorization so
	// Hotbed's own Bearer credential never leaks into the workspace.
	const hasExplicitHotbedAuth = Boolean(request.headers.get("X-Hotbed-Authorization"));
	const out: [string, string][] = [];
	request.headers.forEach((value, key) => {
		const lk = key.toLowerCase();
		if (strip.has(lk) || lk.startsWith("x-hotbed-internal-")) return;
		if (lk === "authorization" && !hasExplicitHotbedAuth) return;
		if (lk === "cookie") {
			const cleaned = stripControllerAuthCookies(value);
			if (cleaned) out.push([key, cleaned]);
			return;
		}
		out.push([key, value]);
	});
	return out;
}

function headersFromPairs(pairs?: [string, string][]): Headers {
	const h = new Headers();
	if (!pairs) return h;
	for (const [k, v] of pairs) {
		try {
			h.append(k, v);
		} catch {
			// skip invalid response header names/values
		}
	}
	return h;
}

function validWsCloseCode(code?: number): number {
	if (
		code === undefined ||
		!Number.isInteger(code) ||
		code < 1000 ||
		code === 1005 ||
		code === 1006 ||
		code === 1015 ||
		code > 4999
	) {
		return 1000;
	}
	return code;
}

function concatBytes(parts: Uint8Array[]): Uint8Array {
	let total = 0;
	for (const p of parts) total += p.byteLength;
	const out = new Uint8Array(total);
	let off = 0;
	for (const p of parts) {
		out.set(p, off);
		off += p.byteLength;
	}
	return out;
}

function isNullBodyStatus(status: number): boolean {
	return status === 101 || status === 204 || status === 205 || status === 304;
}

export function parseProxyPath(
	pathname: string,
	search: string,
): { workspace: string; port: number; upstreamPath: string } | null {
	if (!pathname.startsWith("/proxy/")) return null;
	const rest = pathname.slice("/proxy/".length);
	const firstSlash = rest.indexOf("/");
	if (firstSlash <= 0) return null;
	const workspace = rest.slice(0, firstSlash);
	if (!/^[A-Za-z0-9._-]+$/.test(workspace) || workspace === "." || workspace === "..") {
		return null;
	}
	const afterWs = rest.slice(firstSlash + 1);
	const secondSlash = afterWs.indexOf("/");
	const portStr = secondSlash >= 0 ? afterWs.slice(0, secondSlash) : afterWs;
	if (!/^\d+$/.test(portStr)) return null;
	const port = Number(portStr);
	if (!Number.isInteger(port) || port < 1 || port > 65535) return null;
	const rawPath = secondSlash >= 0 ? afterWs.slice(secondSlash) : "/";
	const upstreamPath = (rawPath.startsWith("/") ? rawPath : "/" + rawPath) + search;
	return { workspace, port, upstreamPath };
}

interface PendingUnary {
	kind: "unary";
	nodeId: string;
	host: string;
	procedure: string;
	ws: WebSocket;
	resolve: (bytes: Uint8Array) => void;
	reject: (err: Error) => void;
	timer: ReturnType<typeof setTimeout>;
	cleanup?: () => void;
}

interface PendingStream {
	kind: "stream";
	nodeId: string;
	host: string;
	procedure: string;
	ws: WebSocket;
	queue: ByteChunkQueue;
	done: boolean;
	error: Error | null;
	notify: (() => void) | null;
	onHeaders?: (headers: Record<string, string>) => void;
}

const MAX_STREAM_QUEUE_BYTES = 16 * 1024 * 1024;
/**
 * How many bytes of a server stream's messages a worker sends before the
 * controller acknowledges them (rpc_ack), as it passes them on at the pace
 * its caller reads them: well inside MAX_STREAM_QUEUE_BYTES, so a stream of
 * any size (a DownloadFiles of gigabytes) never outruns it. A worker from
 * before windows ignores it, and the limit stands alone.
 */
export const STREAM_WINDOW_BYTES = 8 * 1024 * 1024;
/** Acknowledge a stream's bytes in batches of this many, not per message. */
const STREAM_ACK_BYTES = 1024 * 1024;
export const DEFAULT_RECONNECT_WAIT_MS = 5_000;

/** Common interface for invoking reverse-RPCs and inspecting worker tunnel connectivity. */
export interface WorkerTunnel {
	reconnectWaitMs: number;
	isConnected(nodeId: string): boolean;
	connectedNodeIds(): Set<string>;
	/** Best-effort probe of WorkerTunnelDO to heal stale presence cache entries. */
	reconcileNode?(nodeId: string): Promise<void>;
	callUnary<Req extends DescMessage, Res extends DescMessage>(
		nodeId: string,
		host: string,
		procedure: string,
		reqSchema: Req,
		reqMsg: MessageShape<Req>,
		resSchema: Res,
		timeoutMs?: number,
		signal?: AbortSignal,
	): Promise<MessageShape<Res>>;
	callServerStream<Req extends DescMessage, Res extends DescMessage>(
		nodeId: string,
		host: string,
		procedure: string,
		reqSchema: Req,
		reqMsg: MessageShape<Req>,
		resSchema: Res,
		signal?: AbortSignal,
		onHeaders?: (headers: Record<string, string>) => void,
	): AsyncGenerator<MessageShape<Res>>;
	callClientStream<Req extends DescMessage, Res extends DescMessage>(
		nodeId: string,
		host: string,
		procedure: string,
		reqSchema: Req,
		reqs: AsyncIterable<MessageShape<Req>>,
		resSchema: Res,
		timeoutMs: number,
		signal?: AbortSignal,
	): Promise<MessageShape<Res>>;
}

// Binary framing tags for streaming RPC payloads between WorkerTunnelDO and ControllerDO:
// each frame is [1-byte tag][4-byte big-endian payload length][payload bytes].
export const TUNNEL_FRAME_MSG = 1;
export const TUNNEL_FRAME_HEADERS = 2;
export const TUNNEL_FRAME_ERROR = 3;

const EMPTY_BYTES = new Uint8Array(0);
const TEXT_ENCODER = new TextEncoder();
const TEXT_DECODER = new TextDecoder();
const ZERO_COPY_MAX_CHUNK_BYTES = 4096;

/** O(1)-amortized FIFO queue of byte chunks tracking total queued byte length. */
class ByteChunkQueue {
	private items: Uint8Array[] = [];
	private head = 0;
	bytes = 0;

	get length(): number {
		return this.items.length - this.head;
	}

	push(chunk: Uint8Array): void {
		this.items.push(chunk);
		this.bytes += chunk.byteLength;
	}

	shift(): Uint8Array | undefined {
		if (this.head >= this.items.length) return undefined;
		const item = this.items[this.head]!;
		this.items[this.head] = EMPTY_BYTES;
		this.head++;
		this.bytes = Math.max(0, this.bytes - item.byteLength);
		if (this.head === this.items.length) {
			this.items.length = 0;
			this.head = 0;
		} else if (this.head >= 64 && this.head * 2 >= this.items.length) {
			this.items = this.items.slice(this.head);
			this.head = 0;
		}
		return item;
	}
}

export function encodeTunnelFrame(tag: number, payload: Uint8Array): Uint8Array {
	const len = payload.byteLength;
	const out = new Uint8Array(5 + len);
	out[0] = tag;
	out[1] = (len >>> 24) & 0xff;
	out[2] = (len >>> 16) & 0xff;
	out[3] = (len >>> 8) & 0xff;
	out[4] = len & 0xff;
	out.set(payload, 5);
	return out;
}

/**
 * Streaming decoder for [1-byte tag][4-byte big-endian payload length][payload]
 * frames. Queues incoming chunks without concatenating until a full frame is
 * buffered (O(N) total copy instead of O(N^2) across fragmented chunks), and
 * returns zero-copy subarrays when a frame sits inside a single chunk.
 */
export class TunnelFrameDecoder {
	private chunks: Uint8Array[] = [];
	private chunkHead = 0;
	private headOffset = 0;
	private bufferedBytes = 0;

	get pendingBytes(): number {
		return this.bufferedBytes;
	}

	push(chunk: Uint8Array): void {
		if (chunk.byteLength === 0) return;
		this.chunks.push(chunk);
		this.bufferedBytes += chunk.byteLength;
	}

	private advance(n: number): void {
		let rem = n;
		this.bufferedBytes -= n;
		while (rem > 0) {
			const c = this.chunks[this.chunkHead]!;
			const avail = c.byteLength - this.headOffset;
			if (rem < avail) {
				this.headOffset += rem;
				return;
			}
			rem -= avail;
			this.chunks[this.chunkHead] = EMPTY_BYTES;
			this.chunkHead++;
			this.headOffset = 0;
		}
		this.compact();
	}

	private compact(): void {
		if (this.chunkHead === this.chunks.length) {
			this.chunks.length = 0;
			this.chunkHead = 0;
		} else if (this.chunkHead >= 64 && this.chunkHead * 2 >= this.chunks.length) {
			this.chunks = this.chunks.slice(this.chunkHead);
			this.chunkHead = 0;
		}
	}

	private peekHeader(): { tag: number; len: number } {
		const first = this.chunks[this.chunkHead]!;
		const off = this.headOffset;
		if (first.byteLength - off >= 5) {
			const tag = first[off]!;
			const len =
				((first[off + 1]! << 24) |
					(first[off + 2]! << 16) |
					(first[off + 3]! << 8) |
					first[off + 4]!) >>>
				0;
			return { tag, len };
		}
		let idx = this.chunkHead;
		let pos = off;
		const tag = this.chunks[idx]![pos]!;
		const nextByte = (): number => {
			pos++;
			while (pos >= this.chunks[idx]!.byteLength) {
				idx++;
				pos = 0;
			}
			return this.chunks[idx]![pos]!;
		};
		const b1 = nextByte();
		const b2 = nextByte();
		const b3 = nextByte();
		const b4 = nextByte();
		const len = ((b1 << 24) | (b2 << 16) | (b3 << 8) | b4) >>> 0;
		return { tag, len };
	}

	nextFrame(): { tag: number; payload: Uint8Array } | null {
		if (this.bufferedBytes < 5) return null;
		const { tag, len } = this.peekHeader();
		const frameBytes = 5 + len;
		if (this.bufferedBytes < frameBytes) return null;

		const first = this.chunks[this.chunkHead]!;
		const off = this.headOffset;
		if (off + frameBytes <= first.byteLength) {
			const payload =
				len === 0
					? EMPTY_BYTES
					: len * 2 >= first.byteLength || first.byteLength <= ZERO_COPY_MAX_CHUNK_BYTES
						? first.subarray(off + 5, off + frameBytes)
						: first.slice(off + 5, off + frameBytes);
			this.advance(frameBytes);
			return { tag, payload };
		}

		this.advance(5);
		if (len === 0) {
			return { tag, payload: EMPTY_BYTES };
		}
		const headChunk = this.chunks[this.chunkHead]!;
		if (this.headOffset + len <= headChunk.byteLength) {
			const start = this.headOffset;
			const payload =
				len * 2 >= headChunk.byteLength || headChunk.byteLength <= ZERO_COPY_MAX_CHUNK_BYTES
					? headChunk.subarray(start, start + len)
					: headChunk.slice(start, start + len);
			this.advance(len);
			return { tag, payload };
		}

		const payload = new Uint8Array(len);
		let dst = 0;
		let rem = len;
		this.bufferedBytes -= len;
		while (rem > 0) {
			const c = this.chunks[this.chunkHead]!;
			const avail = c.byteLength - this.headOffset;
			const take = Math.min(rem, avail);
			payload.set(c.subarray(this.headOffset, this.headOffset + take), dst);
			dst += take;
			rem -= take;
			if (take < avail) {
				this.headOffset += take;
			} else {
				this.chunks[this.chunkHead] = EMPTY_BYTES;
				this.chunkHead++;
				this.headOffset = 0;
			}
		}
		this.compact();
		return { tag, payload };
	}
}

export async function* readTunnelFrames(
	stream: ReadableStream<Uint8Array>,
	signal?: AbortSignal,
): AsyncGenerator<{ tag: number; payload: Uint8Array }> {
	const reader = stream.getReader();
	const onAbort = () => {
		void reader.cancel().catch(() => {});
	};
	if (signal?.aborted) {
		onAbort();
	} else {
		signal?.addEventListener("abort", onAbort, { once: true });
	}
	const decoder = new TunnelFrameDecoder();
	try {
		while (!signal?.aborted) {
			let frame = decoder.nextFrame();
			while (frame !== null) {
				yield frame;
				if (signal?.aborted) return;
				frame = decoder.nextFrame();
			}
			const { done, value } = await reader.read();
			if (done) break;
			if (value && value.byteLength > 0) {
				decoder.push(value);
			}
		}
	} finally {
		signal?.removeEventListener("abort", onAbort);
		try {
			reader.releaseLock();
		} catch {
			// ignore
		}
	}
}

type PendingCall = PendingUnary | PendingStream;

/**
 * A worker's rpc_err as the error its caller gets. The controller deploys
 * before its workers, so a new procedure meets workers built before it,
 * which have no handler for it: they refuse it as unimplemented
 * ('procedure "X" not registered'), or, before the tunnel's streams said
 * HTTP/2, a stream as INTERNAL "HTTP Version Not Supported" (Connect's 505
 * for a stream of unknown type over HTTP/1.1). Say what that means.
 */
function workerRpcError(
	msg: Extract<TunnelUpMessage, { type: "rpc_err" }>,
	call: { host: string; procedure: string },
): HotbedError {
	const code = (msg.code as HotbedError["code"]) || ErrorCode.Internal;
	const message = msg.message ?? "";
	const unknown =
		(code === ErrorCode.PlatformNotSupported &&
			message === `procedure "${call.procedure}" not registered`) ||
		(code === ErrorCode.Internal && message === "HTTP Version Not Supported");
	if (unknown) {
		return hotbedError(
			ErrorCode.PlatformNotSupported,
			`${call.host}'s worker does not serve ${call.procedure}: its build predates the controller's`,
			{
				suggestion:
					"it serves it once it upgrades to the controller's build: hotbed nodes shows each worker's",
			},
		);
	}
	return new HotbedError(code, message || "worker RPC failed", {
		suggestion: msg.suggestion ?? "",
		retryable: Boolean(msg.retryable),
	});
}

type Uint8ArrayWithBase64 = Uint8ArrayConstructor & {
	fromBase64?: (b64: string) => Uint8Array;
};

function encodeBase64(bytes: Uint8Array): string {
	if (bytes.byteLength === 0) return "";
	const native = bytes as Uint8Array & { toBase64?: () => string };
	if (typeof native.toBase64 === "function") {
		return native.toBase64();
	}
	let bin = "";
	const chunk = 0x8000;
	for (let i = 0; i < bytes.length; i += chunk) {
		bin += String.fromCharCode(...bytes.subarray(i, i + chunk));
	}
	return btoa(bin);
}

function decodeBase64(b64: string): Uint8Array {
	if (!b64) return new Uint8Array(0);
	const ctor = Uint8Array as Uint8ArrayWithBase64;
	if (typeof ctor.fromBase64 === "function") {
		return ctor.fromBase64(b64);
	}
	const bin = atob(b64);
	const out = new Uint8Array(bin.length);
	for (let i = 0; i < bin.length; i++) {
		out[i] = bin.charCodeAt(i);
	}
	return out;
}

/**
 * Manages persistent worker WebSocket connections inside ControllerDO
 * using Cloudflare's WebSocket Hibernation API so idle sockets survive
 * DO hibernation and active reverse-RPC calls multiplex cleanly.
 */
export class WorkerTunnelHub {
	private readonly ctx: DurableObjectState;
	private readonly pending = new Map<string, PendingCall>();
	private readonly pipes = new Map<string, PipeHandlers & { nodeId: string; ws: WebSocket }>();
	private readonly httpProxies = new Map<string, PendingHttpProxy>();
	private readonly wsProxies = new Map<string, PendingWsProxy>();
	private readonly connectWaiters = new Map<string, Set<() => void>>();
	private readonly lastInboundAt = new WeakMap<WebSocket, number>();
	/**
	 * How long a call waits for a disconnected worker to reconnect before
	 * failing WorkerUnreachable. Tests shorten it (POST /__test/config
	 * reconnectWaitMs) to measure the caller's own ride-out.
	 */
	reconnectWaitMs: number;
	/**
	 * Periodic liveness check interval for in-flight unary / client-stream RPCs.
	 * Catches sockets that die without delivering a webSocketClose callback
	 * (e.g. a DO isolate draining across a deploy) so a 15-minute Sync does not
	 * sit silent until SYNC_RPC_TIMEOUT_MS expires (#19082).
	 */
	socketLivenessPollMs = 5_000;
	/** Idle window during an in-flight RPC before sending an active tunnel probe. */
	socketLivenessPingAfterMs = 10_000;
	/** Time after a `tunnel_ping` probe without any inbound frame before failing the RPC. */
	socketLivenessPongTimeoutMs = 15_000;

	constructor(ctx: DurableObjectState, reconnectWaitMs = DEFAULT_RECONNECT_WAIT_MS) {
		this.ctx = ctx;
		this.reconnectWaitMs = reconnectWaitMs;
		// Auto-reply to worker keepalive pings without waking the DO from hibernation.
		this.ctx.setWebSocketAutoResponse(new WebSocketRequestResponsePair("ping", "pong"));
	}

	/** Accepts an upgraded WebSocket from a worker, replacing any stale socket for the same node. */
	accept(server: WebSocket, attachment: WorkerSocketAttachment): void {
		// Close any superseded sockets for this nodeId so at most one active tunnel exists per node.
		for (const existing of this.ctx.getWebSockets(attachment.nodeId)) {
			if (existing === server) continue;
			try {
				existing.close(1012, "superseded by newer connection");
			} catch {
				// ignore already-closed socket
			}
		}
		// Always fail pending calls/pipes from any previous socket for this nodeId,
		// even if the closed socket already left getWebSockets() before webSocketClose fired.
		this.failPendingForNodeExcept(
			attachment.nodeId,
			server,
			hotbedError(ErrorCode.WorkerUnreachable, `${attachment.hostname} reconnected`, {
				retryable: true,
			}),
		);
		this.ctx.acceptWebSocket(server, [attachment.nodeId, `host:${attachment.hostname}`]);
		server.serializeAttachment(attachment);
		this.lastInboundAt.set(server, Date.now());
		this.notifyConnected(attachment.nodeId);
	}

	/**
	 * Monitors an in-flight RPC's socket without waking idle/hibernated DOs:
	 * 1. Fails immediately if readyState leaves OPEN or the socket leaves ctx.getWebSockets(nodeId).
	 * 2. After `socketLivenessPingAfterMs` of silence on ws, sends a `tunnel_ping` (for workers
	 *    advertising `tunnel-ping`) or legacy `"ping"`, failing immediately if send() throws.
	 * 3. For `tunnel-ping` workers, fails if no inbound message (including `tunnel_pong`) arrives
	 *    within `socketLivenessPongTimeoutMs` — catching draining DO isolates where workerd keeps
	 *    readyState === OPEN after the worker's TCP connection already saw EOF (#19082).
	 */
	private watchSocketLiveness(
		ws: WebSocket,
		nodeId: string,
		host: string,
		supportsPing: boolean,
		onDead: (err: HotbedError) => void,
	): () => void {
		if (this.socketLivenessPollMs <= 0) return () => {};
		const startedAt = Date.now();
		let probeSentAt = 0;
		let lastLegacyProbeAt = 0;
		let stopped = false;
		let timer: ReturnType<typeof setInterval> | undefined;
		const stop = () => {
			stopped = true;
			if (timer !== undefined) {
				clearInterval(timer);
				timer = undefined;
			}
		};
		const fail = (message: string) => {
			stop();
			onDead(
				hotbedError(ErrorCode.WorkerUnreachable, message, {
					retryable: true,
				}),
			);
		};
		timer = setInterval(() => {
			if (stopped) return;
			if (ws.readyState !== WebSocket.OPEN || !this.ctx.getWebSockets(nodeId).includes(ws)) {
				fail(`${host} disconnected`);
				return;
			}
			const now = Date.now();
			const lastSeen = Math.max(startedAt, this.lastInboundAt.get(ws) ?? 0);
			if (supportsPing) {
				if (probeSentAt > 0) {
					if (lastSeen >= probeSentAt) {
						probeSentAt = 0;
					} else if (now - probeSentAt >= this.socketLivenessPongTimeoutMs) {
						fail(`${host} tunnel unresponsive`);
						return;
					}
				}
				if (probeSentAt === 0 && now - lastSeen >= this.socketLivenessPingAfterMs) {
					probeSentAt = now;
					try {
						ws.send(
							JSON.stringify({
								type: "tunnel_ping",
								id: randomHex(4),
							} satisfies TunnelDownMessage),
						);
					} catch {
						fail(`${host} disconnected`);
					}
				}
			} else if (now - Math.max(lastSeen, lastLegacyProbeAt) >= this.socketLivenessPingAfterMs) {
				lastLegacyProbeAt = now;
				try {
					ws.send("ping");
				} catch {
					fail(`${host} disconnected`);
				}
			}
		}, this.socketLivenessPollMs);
		return stop;
	}

	private notifyConnected(nodeId: string): void {
		const waiters = this.connectWaiters.get(nodeId);
		if (!waiters || waiters.size === 0) return;
		this.connectWaiters.delete(nodeId);
		for (const wake of waiters) {
			wake();
		}
	}

	/**
	 * Returns the active WebSocket for nodeId, waiting up to waitMs for a
	 * briefly disconnected worker to reconnect its /ws/worker tunnel.
	 */
	private async waitForSocket(
		nodeId: string,
		waitMs: number,
		signal?: AbortSignal,
	): Promise<{ ws: WebSocket; meta: WorkerSocketAttachment } | null> {
		const immediate = this.socketFor(nodeId);
		if (immediate) return immediate;
		if (waitMs <= 0 || signal?.aborted) return null;

		await new Promise<void>((resolve) => {
			let settled = false;
			const finish = () => {
				if (settled) return;
				settled = true;
				clearTimeout(timer);
				signal?.removeEventListener("abort", finish);
				const set = this.connectWaiters.get(nodeId);
				if (set) {
					set.delete(finish);
					if (set.size === 0) this.connectWaiters.delete(nodeId);
				}
				resolve();
			};
			let set = this.connectWaiters.get(nodeId);
			if (!set) {
				set = new Set();
				this.connectWaiters.set(nodeId, set);
			}
			set.add(finish);
			const timer = setTimeout(finish, waitMs);
			signal?.addEventListener("abort", finish, { once: true });
			// Re-check in case accept() landed before the waiter was registered.
			if (this.socketFor(nodeId)) {
				finish();
			}
		});
		if (signal?.aborted) return null;
		return this.socketFor(nodeId);
	}

	private openSocketsFor(nodeId: string): Array<{ ws: WebSocket; meta: WorkerSocketAttachment }> {
		const out: Array<{ ws: WebSocket; meta: WorkerSocketAttachment }> = [];
		for (const ws of this.ctx.getWebSockets(nodeId)) {
			if (ws.readyState !== WebSocket.OPEN) continue;
			const meta = (ws.deserializeAttachment() as WorkerSocketAttachment | null) ?? {
				nodeId,
				hostname: nodeId,
				connectedAt: 0,
			};
			out.push({ ws, meta });
		}
		out.sort((a, b) => a.meta.connectedAt - b.meta.connectedAt);
		return out;
	}

	/** Returns the active WebSocket for nodeId (works across hibernation via ctx.getWebSockets). */
	private socketFor(nodeId: string): { ws: WebSocket; meta: WorkerSocketAttachment } | null {
		const sockets = this.openSocketsFor(nodeId);
		if (sockets.length === 0) return null;
		return sockets[sockets.length - 1];
	}

	isConnected(nodeId: string): boolean {
		return this.openSocketsFor(nodeId).length > 0;
	}

	/** Returns the active socket's connection ID for nodeId, or null if disconnected. */
	activeConnection(nodeId: string): { connected: boolean; connId: string } {
		const sock = this.socketFor(nodeId);
		if (!sock) return { connected: false, connId: "" };
		return { connected: true, connId: sock.meta.connId ?? "" };
	}

	/** Reports whether nodeId still has another open socket besides excludingWs. */
	hasOtherOpenSocket(nodeId: string, excludingWs: WebSocket): boolean {
		for (const ws of this.ctx.getWebSockets(nodeId)) {
			if (ws !== excludingWs && ws.readyState === WebSocket.OPEN) {
				return true;
			}
		}
		return false;
	}

	/** Cancels an in-flight unary or streaming RPC by call ID. */
	cancelCall(id: string): void {
		const call = this.pending.get(id);
		if (!call) return;
		this.pending.delete(id);
		try {
			call.ws.send(JSON.stringify({ type: "rpc_cancel", id } satisfies TunnelDownMessage));
		} catch {
			// ignore
		}
		if (call.kind === "unary") {
			clearTimeout(call.timer);
			call.cleanup?.();
			call.reject(hotbedError(ErrorCode.Internal, `${call.host}: ${call.procedure} canceled`));
		} else {
			call.done = true;
			const notify = call.notify;
			call.notify = null;
			notify?.();
		}
	}

	connectedNodeIds(): Set<string> {
		const ids = new Set<string>();
		for (const ws of this.ctx.getWebSockets()) {
			if (ws.readyState !== WebSocket.OPEN) continue;
			const meta = ws.deserializeAttachment() as
				| (Partial<WorkerSocketAttachment> & { kind?: string })
				| null;
			if (meta?.kind === "question-bridge") continue;
			if (meta?.nodeId) ids.add(meta.nodeId);
		}
		return ids;
	}

	handleMessage(ws: WebSocket, message: string | ArrayBuffer): void {
		this.lastInboundAt.set(ws, Date.now());
		const text =
			typeof message === "string" ? message : TEXT_DECODER.decode(new Uint8Array(message));
		if (text === "ping") {
			ws.send("pong");
			return;
		}
		let msg: TunnelUpMessage;
		try {
			msg = JSON.parse(text) as TunnelUpMessage;
		} catch {
			return;
		}
		if (msg.type === "tunnel_pong") {
			return;
		}
		if (msg.type === "pipe_opened" || msg.type === "pipe_data" || msg.type === "pipe_close") {
			const pipe = this.pipes.get(msg.id);
			if (!pipe || pipe.ws !== ws) return;
			if (msg.type === "pipe_opened") pipe.onOpened();
			else if (msg.type === "pipe_data") {
				let bytes: Uint8Array;
				try {
					bytes = decodeBase64(msg.body);
				} catch {
					this.pipes.delete(msg.id);
					pipe.onClose("worker tunnel sent invalid base64 payload");
					return;
				}
				pipe.onData(bytes);
			} else {
				this.pipes.delete(msg.id);
				pipe.onClose(msg.message ?? "");
			}
			return;
		}
		if (
			msg.type === "http_res" ||
			msg.type === "http_res_body" ||
			msg.type === "http_res_end" ||
			msg.type === "http_err"
		) {
			this.handleHttpProxyMessage(ws, msg);
			return;
		}
		if (
			msg.type === "ws_opened" ||
			msg.type === "ws_err" ||
			msg.type === "ws_msg" ||
			msg.type === "ws_close"
		) {
			this.handleWsProxyMessage(ws, msg);
			return;
		}
		const call = this.pending.get(msg.id);
		if (!call || call.ws !== ws) return;

		if (msg.type === "rpc_msg") {
			let bytes: Uint8Array;
			try {
				bytes = decodeBase64(msg.body);
			} catch {
				const err = hotbedError(ErrorCode.Internal, "worker tunnel sent invalid base64 payload");
				if (call.kind === "unary") {
					clearTimeout(call.timer);
					call.cleanup?.();
					this.pending.delete(msg.id);
					call.reject(err);
				} else {
					call.error = err;
					call.done = true;
					this.pending.delete(msg.id);
					const notify = call.notify;
					call.notify = null;
					notify?.();
				}
				return;
			}
			if (call.kind === "unary") {
				clearTimeout(call.timer);
				call.cleanup?.();
				this.pending.delete(msg.id);
				call.resolve(bytes);
			} else {
				if (msg.headers && call.onHeaders) {
					call.onHeaders(msg.headers);
					call.onHeaders = undefined;
				}
				if (call.queue.bytes + bytes.byteLength > MAX_STREAM_QUEUE_BYTES) {
					call.error = hotbedError(
						ErrorCode.Internal,
						"worker stream exceeded controller buffer limit",
						{ retryable: true },
					);
					call.done = true;
					this.pending.delete(msg.id);
					try {
						ws.send(JSON.stringify({ type: "rpc_cancel", id: msg.id } satisfies TunnelDownMessage));
					} catch {
						// ignore
					}
					const notify = call.notify;
					call.notify = null;
					notify?.();
					return;
				}
				call.queue.push(bytes);
				const notify = call.notify;
				call.notify = null;
				notify?.();
			}
			return;
		}

		if (msg.type === "rpc_end") {
			if (call.kind === "unary") {
				clearTimeout(call.timer);
				call.cleanup?.();
				this.pending.delete(msg.id);
				call.resolve(new Uint8Array(0));
			} else {
				call.done = true;
				this.pending.delete(msg.id);
				const notify = call.notify;
				call.notify = null;
				notify?.();
			}
			return;
		}

		if (msg.type === "rpc_err") {
			const err = workerRpcError(msg, call);
			if (call.kind === "unary") {
				clearTimeout(call.timer);
				call.cleanup?.();
				this.pending.delete(msg.id);
				call.reject(err);
			} else {
				call.error = err;
				call.done = true;
				this.pending.delete(msg.id);
				const notify = call.notify;
				call.notify = null;
				notify?.();
			}
		}
	}

	handleClose(ws: WebSocket, _code: number, reason: string): void {
		const meta = ws.deserializeAttachment() as WorkerSocketAttachment | null;
		const host = meta?.hostname || meta?.nodeId || "worker";
		// Every pending call and pipe dispatched on ws can only ever be answered
		// on ws; fail them unconditionally even if a newer socket has already connected.
		this.failPendingForSocket(
			ws,
			hotbedError(
				ErrorCode.WorkerUnreachable,
				`${host} disconnected${reason ? `: ${reason}` : ""}`,
				{ retryable: true },
			),
		);
	}

	private failPendingForSocket(ws: WebSocket, err: HotbedError): void {
		this.failPendingWhere((entry) => entry.ws === ws, err);
	}

	private failPendingForNodeExcept(nodeId: string, keep: WebSocket, err: HotbedError): void {
		this.failPendingWhere((entry) => entry.nodeId === nodeId && entry.ws !== keep, err);
	}

	private failPendingWhere(
		match: (entry: { nodeId: string; ws: WebSocket }) => boolean,
		err: HotbedError,
	): void {
		for (const [id, pipe] of this.pipes) {
			if (!match(pipe)) continue;
			this.pipes.delete(id);
			pipe.onClose(err.message);
		}
		for (const [id, proxy] of this.httpProxies) {
			if (!match(proxy)) continue;
			this.httpProxies.delete(id);
			clearTimeout(proxy.timer);
			if (!proxy.headersSettled) {
				proxy.headersSettled = true;
				proxy.rejectHeaders(err);
			} else {
				proxy.error = err;
				proxy.done = true;
				const notify = proxy.notify;
				proxy.notify = null;
				notify?.();
			}
		}
		for (const [id, wsp] of this.wsProxies) {
			if (!match(wsp)) continue;
			this.wsProxies.delete(id);
			clearTimeout(wsp.timer);
			if (!wsp.opened) {
				wsp.opened = true;
				wsp.rejectOpen(err);
			} else if (wsp.clientServer) {
				try {
					wsp.clientServer.close(1011, err.message.slice(0, 120));
				} catch {
					// already closed
				}
			}
		}
		for (const [id, call] of this.pending) {
			if (!match(call)) continue;
			this.pending.delete(id);
			if (call.kind === "unary") {
				clearTimeout(call.timer);
				call.cleanup?.();
				call.reject(err);
			} else {
				call.error = err;
				call.done = true;
				const notify = call.notify;
				call.notify = null;
				notify?.();
			}
		}
	}

	/** Invokes a unary WorkspaceService RPC on a connected worker over its WebSocket tunnel. */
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
		const bytes = await this.callUnaryRaw({
			nodeId,
			host,
			procedure,
			body: toBinary(reqSchema, reqMsg),
			timeoutMs,
			signal,
		});
		return fromBinary(resSchema, bytes);
	}

	/** Raw-bytes unary RPC over the worker WebSocket tunnel (used by WorkerTunnelDO). */
	async callUnaryRaw(opts: {
		id?: string;
		nodeId: string;
		host: string;
		procedure: string;
		body: Uint8Array;
		timeoutMs?: number;
		reconnectWaitMs?: number;
		signal?: AbortSignal;
	}): Promise<Uint8Array> {
		const { nodeId, host, procedure, signal } = opts;
		const timeoutMs = opts.timeoutMs ?? 30_000;
		const reconnectWait = opts.reconnectWaitMs ?? this.reconnectWaitMs;
		if (signal?.aborted) {
			throw abortError(host, procedure, signal);
		}
		const waitMs = Math.min(reconnectWait, timeoutMs);
		let sock = await this.waitForSocket(nodeId, waitMs, signal);
		if (signal?.aborted) {
			throw abortError(host, procedure, signal);
		}
		if (!sock) {
			throw hotbedError(
				ErrorCode.WorkerUnreachable,
				`${host} has no active controller WebSocket tunnel`,
				{
					retryable: true,
					suggestion: "check that the worker is running and connected to the controller",
				},
			);
		}
		const id = opts.id || randomHex(8);
		const body = encodeBase64(opts.body);
		const frame: TunnelDownMessage = {
			type: "rpc_req",
			id,
			procedure,
			body,
			stream: false,
		};
		const frameJSON = JSON.stringify(frame);

		// Register pending before send so an immediate reply cannot beat registration.
		// If send() throws synchronously on a dying socket, wait once for a replacement
		// socket and retry sending the exact same frame (it never left the DO).
		const sendWithReconnect = async (): Promise<Uint8Array> => {
			for (let attempt = 0; attempt < 2; attempt++) {
				const curSock = sock!;
				let sendErrMsg = "";
				const p = new Promise<Uint8Array>((resolve, reject) => {
					const sendCancel = () => {
						try {
							curSock.ws.send(
								JSON.stringify({ type: "rpc_cancel", id } satisfies TunnelDownMessage),
							);
						} catch {
							// ignore
						}
					};
					const onAbort = () => {
						cleanup();
						clearTimeout(timer);
						this.pending.delete(id);
						sendCancel();
						reject(abortError(host, procedure, signal));
					};
					let stopLiveness = () => {};
					const cleanup = () => {
						stopLiveness();
						signal?.removeEventListener("abort", onAbort);
					};
					const timer = setTimeout(() => {
						cleanup();
						this.pending.delete(id);
						sendCancel();
						reject(
							hotbedError(ErrorCode.WorkerUnreachable, `${host}: ${procedure} timed out`, {
								retryable: true,
							}),
						);
					}, timeoutMs);
					stopLiveness = this.watchSocketLiveness(
						curSock.ws,
						nodeId,
						host,
						Boolean(curSock.meta.tunnelPing),
						(err) => {
							if (!this.pending.delete(id)) return;
							clearTimeout(timer);
							cleanup();
							reject(err);
						},
					);
					signal?.addEventListener("abort", onAbort, { once: true });
					this.pending.set(id, {
						kind: "unary",
						nodeId,
						host,
						procedure,
						ws: curSock.ws,
						resolve,
						reject,
						timer,
						cleanup,
					});
					try {
						curSock.ws.send(frameJSON);
					} catch (err) {
						clearTimeout(timer);
						cleanup();
						this.pending.delete(id);
						sendErrMsg = err instanceof Error ? err.message : String(err);
						resolve(new Uint8Array(0));
					}
				});
				if (!sendErrMsg) {
					return await p;
				}
				if (attempt === 0) {
					const next = await this.waitForSocket(nodeId, waitMs, signal);
					if (signal?.aborted) {
						throw abortError(host, procedure, signal);
					}
					if (next && next.ws !== curSock.ws) {
						sock = next;
						continue;
					}
				}
				throw hotbedError(
					ErrorCode.WorkerUnreachable,
					`${host}: send over tunnel failed: ${sendErrMsg}`,
					{ retryable: true },
				);
			}
			throw hotbedError(ErrorCode.WorkerUnreachable, `${host}: send over tunnel failed`, {
				retryable: true,
			});
		};

		return sendWithReconnect();
	}

	/**
	 * Opens a raw-bytes server-streaming RPC and returns a framed ReadableStream
	 * (`TUNNEL_FRAME_HEADERS`, `TUNNEL_FRAME_MSG`, `TUNNEL_FRAME_ERROR`) with
	 * flow-control acks driven by the reader pulling chunks (used by WorkerTunnelDO).
	 */
	async openServerStreamRaw(opts: {
		id?: string;
		nodeId: string;
		host: string;
		procedure: string;
		body: Uint8Array;
		reconnectWaitMs?: number;
	}): Promise<ReadableStream<Uint8Array>> {
		const { nodeId, host, procedure } = opts;
		const reconnectWait = opts.reconnectWaitMs ?? this.reconnectWaitMs;
		let sock = await this.waitForSocket(nodeId, reconnectWait);
		if (!sock) {
			throw hotbedError(
				ErrorCode.WorkerUnreachable,
				`${host} has no active controller WebSocket tunnel`,
				{ retryable: true },
			);
		}
		const id = opts.id || randomHex(8);
		const frame: TunnelDownMessage = {
			type: "rpc_req",
			id,
			procedure,
			body: encodeBase64(opts.body),
			stream: true,
			window: STREAM_WINDOW_BYTES,
		};
		const frameJSON = JSON.stringify(frame);
		let pendingHeaders: Record<string, string> | null = null;
		const state: PendingStream = {
			kind: "stream",
			nodeId,
			host,
			procedure,
			ws: sock.ws,
			queue: new ByteChunkQueue(),
			done: false,
			error: null,
			notify: null,
			onHeaders: (headers) => {
				pendingHeaders = headers;
			},
		};
		this.pending.set(id, state);

		let sent = false;
		let lastSendErr: unknown = null;
		for (let attempt = 0; attempt < 2; attempt++) {
			try {
				state.ws = sock.ws;
				sock.ws.send(frameJSON);
				sent = true;
				break;
			} catch (err) {
				lastSendErr = err;
				if (attempt === 0) {
					const prevWs = sock.ws;
					const next = await this.waitForSocket(nodeId, reconnectWait);
					if (next && next.ws !== prevWs) {
						sock = next;
						continue;
					}
				}
			}
		}
		if (!sent) {
			this.pending.delete(id);
			throw hotbedError(
				ErrorCode.WorkerUnreachable,
				`${host}: send over tunnel failed: ${lastSendErr instanceof Error ? lastSendErr.message : String(lastSendErr)}`,
				{ retryable: true },
			);
		}

		let unacked = 0;
		return new ReadableStream<Uint8Array>({
			pull: async (controller) => {
				while (true) {
					if (pendingHeaders !== null) {
						const h = pendingHeaders;
						pendingHeaders = null;
						controller.enqueue(
							encodeTunnelFrame(TUNNEL_FRAME_HEADERS, TEXT_ENCODER.encode(JSON.stringify(h))),
						);
						return;
					}
					const bytes = state.queue.shift();
					if (bytes !== undefined) {
						controller.enqueue(encodeTunnelFrame(TUNNEL_FRAME_MSG, bytes));
						unacked += bytes.byteLength;
						if (unacked >= STREAM_ACK_BYTES && !state.done) {
							try {
								state.ws.send(
									JSON.stringify({
										type: "rpc_ack",
										id,
										bytes: unacked,
									} satisfies TunnelDownMessage),
								);
							} catch {
								// socket gone; close handler fails the stream
							}
							unacked = 0;
						}
						return;
					}
					if (state.error) {
						const he = fromUnknownError(state.error);
						controller.enqueue(
							encodeTunnelFrame(
								TUNNEL_FRAME_ERROR,
								TEXT_ENCODER.encode(
									JSON.stringify({
										code: he.code,
										message: he.message,
										suggestion: he.suggestion,
										retryable: he.retryable,
									}),
								),
							),
						);
						controller.close();
						return;
					}
					if (state.done) {
						controller.close();
						return;
					}
					await new Promise<void>((resolve) => {
						state.notify = resolve;
					});
				}
			},
			cancel: () => {
				state.done = true;
				if (this.pending.delete(id)) {
					try {
						state.ws.send(JSON.stringify({ type: "rpc_cancel", id } satisfies TunnelDownMessage));
					} catch {
						// ignore
					}
				}
				const notify = state.notify;
				state.notify = null;
				notify?.();
			},
		});
	}

	/** Raw-bytes client-streaming RPC reading framed `TUNNEL_FRAME_MSG` chunks (used by WorkerTunnelDO). */
	async callClientStreamRaw(opts: {
		id?: string;
		nodeId: string;
		host: string;
		procedure: string;
		stream: ReadableStream<Uint8Array>;
		timeoutMs: number;
		reconnectWaitMs?: number;
	}): Promise<Uint8Array> {
		const { nodeId, host, procedure, stream, timeoutMs } = opts;
		const reconnectWait = opts.reconnectWaitMs ?? this.reconnectWaitMs;
		const sock = await this.waitForSocket(nodeId, reconnectWait);
		if (!sock) {
			try {
				await stream.cancel();
			} catch {
				// ignore
			}
			throw hotbedError(
				ErrorCode.WorkerUnreachable,
				`${host} has no active controller WebSocket tunnel`,
				{
					retryable: true,
					suggestion: "check that the worker is running and connected to the controller",
				},
			);
		}
		const id = opts.id || randomHex(8);
		const cancel = () => {
			try {
				sock.ws.send(JSON.stringify({ type: "rpc_cancel", id } satisfies TunnelDownMessage));
			} catch {
				// ignore
			}
		};
		let settled = false;
		const stopRead = new AbortController();
		const result = new Promise<Uint8Array>((resolve, reject) => {
			let stopLiveness = () => {};
			const cleanup = () => {
				settled = true;
				stopLiveness();
				stopRead.abort();
			};
			const timer = setTimeout(() => {
				cleanup();
				this.pending.delete(id);
				cancel();
				reject(
					hotbedError(ErrorCode.WorkerUnreachable, `${host}: ${procedure} timed out`, {
						retryable: true,
					}),
				);
			}, timeoutMs);
			stopLiveness = this.watchSocketLiveness(
				sock.ws,
				nodeId,
				host,
				Boolean(sock.meta.tunnelPing),
				(err) => {
					if (!this.pending.delete(id)) return;
					clearTimeout(timer);
					cleanup();
					reject(err);
				},
			);
			this.pending.set(id, {
				kind: "unary",
				nodeId,
				host,
				procedure,
				ws: sock.ws,
				resolve,
				reject,
				timer,
				cleanup,
			});
		});
		result.catch(() => {});
		try {
			sock.ws.send(
				JSON.stringify({
					type: "rpc_req",
					id,
					procedure,
					body: "",
					stream: false,
					clientStream: true,
				} satisfies TunnelDownMessage),
			);
			for await (const frame of readTunnelFrames(stream, stopRead.signal)) {
				if (settled || !this.pending.has(id)) break;
				if (frame.tag !== TUNNEL_FRAME_MSG) continue;
				sock.ws.send(
					JSON.stringify({
						type: "rpc_send",
						id,
						body: encodeBase64(frame.payload),
					} satisfies TunnelDownMessage),
				);
			}
			if (this.pending.has(id)) {
				sock.ws.send(JSON.stringify({ type: "rpc_close_send", id } satisfies TunnelDownMessage));
			}
		} catch (err) {
			if (settled) {
				return await result;
			}
			const call = this.pending.get(id);
			this.pending.delete(id);
			if (call?.kind === "unary") {
				clearTimeout(call.timer);
				call.cleanup?.();
			}
			cancel();
			if (err instanceof HotbedError) throw err;
			throw hotbedError(
				ErrorCode.WorkerUnreachable,
				`${host}: send over tunnel failed: ${err instanceof Error ? err.message : String(err)}`,
				{ retryable: true },
			);
		}
		return await result;
	}

	/** Invokes a server-streaming WorkspaceService RPC on a connected worker over its WebSocket tunnel. */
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
		if (signal?.aborted) {
			return;
		}
		let sock = await this.waitForSocket(nodeId, this.reconnectWaitMs, signal);
		if (signal?.aborted) {
			return;
		}
		if (!sock) {
			throw hotbedError(
				ErrorCode.WorkerUnreachable,
				`${host} has no active controller WebSocket tunnel`,
				{ retryable: true },
			);
		}
		const id = randomHex(8);
		const body = encodeBase64(toBinary(reqSchema, reqMsg));
		const frame: TunnelDownMessage = {
			type: "rpc_req",
			id,
			procedure,
			body,
			stream: true,
			window: STREAM_WINDOW_BYTES,
		};
		const frameJSON = JSON.stringify(frame);
		const state: PendingStream = {
			kind: "stream",
			nodeId,
			host,
			procedure,
			ws: sock.ws,
			queue: new ByteChunkQueue(),
			done: false,
			error: null,
			notify: null,
			onHeaders,
		};
		this.pending.set(id, state);

		const onAbort = () => {
			state.done = true;
			this.pending.delete(id);
			try {
				state.ws.send(JSON.stringify({ type: "rpc_cancel", id } satisfies TunnelDownMessage));
			} catch {
				// ignore
			}
			const notify = state.notify;
			state.notify = null;
			notify?.();
		};
		signal?.addEventListener("abort", onAbort, { once: true });

		let sent = false;
		let lastSendErr: unknown = null;
		for (let attempt = 0; attempt < 2; attempt++) {
			try {
				state.ws = sock.ws;
				sock.ws.send(frameJSON);
				sent = true;
				break;
			} catch (err) {
				lastSendErr = err;
				if (attempt === 0) {
					const prevWs = sock.ws;
					const next = await this.waitForSocket(nodeId, this.reconnectWaitMs, signal);
					if (signal?.aborted) {
						this.pending.delete(id);
						signal.removeEventListener("abort", onAbort);
						return;
					}
					if (next && next.ws !== prevWs) {
						sock = next;
						continue;
					}
				}
			}
		}
		if (!sent) {
			this.pending.delete(id);
			signal?.removeEventListener("abort", onAbort);
			throw hotbedError(
				ErrorCode.WorkerUnreachable,
				`${host}: send over tunnel failed: ${lastSendErr instanceof Error ? lastSendErr.message : String(lastSendErr)}`,
				{ retryable: true },
			);
		}

		// Bytes passed on to the caller the worker has not been told of.
		let unacked = 0;
		try {
			while (true) {
				let bytes = state.queue.shift();
				while (bytes !== undefined) {
					yield fromBinary(resSchema, bytes);
					// The caller asked for the next: it has this one.
					unacked += bytes.byteLength;
					if (unacked >= STREAM_ACK_BYTES && !state.done) {
						try {
							state.ws.send(
								JSON.stringify({ type: "rpc_ack", id, bytes: unacked } satisfies TunnelDownMessage),
							);
						} catch {
							// The socket is gone; its close fails the call.
						}
						unacked = 0;
					}
					bytes = state.queue.shift();
				}
				if (state.error) throw state.error;
				if (state.done) return;
				await new Promise<void>((resolve) => {
					state.notify = resolve;
				});
			}
		} finally {
			signal?.removeEventListener("abort", onAbort);
			if (this.pending.has(id)) {
				this.pending.delete(id);
				try {
					sock.ws.send(JSON.stringify({ type: "rpc_cancel", id } satisfies TunnelDownMessage));
				} catch {
					// ignore
				}
			}
		}
	}

	/**
	 * Invokes a client-streaming WorkspaceService RPC (Sync) on a connected
	 * worker over its WebSocket tunnel: each of reqs in an rpc_send frame, in
	 * order, then rpc_close_send; the worker answers with one message.
	 */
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
		const sock = await this.waitForSocket(nodeId, this.reconnectWaitMs, signal);
		if (signal?.aborted) {
			throw abortError(host, procedure, signal);
		}
		if (!sock) {
			throw hotbedError(
				ErrorCode.WorkerUnreachable,
				`${host} has no active controller WebSocket tunnel`,
				{
					retryable: true,
					suggestion: "check that the worker is running and connected to the controller",
				},
			);
		}
		const id = randomHex(8);
		const cancel = () => {
			try {
				sock.ws.send(JSON.stringify({ type: "rpc_cancel", id } satisfies TunnelDownMessage));
			} catch {
				// ignore
			}
		};
		let settled = false;
		const result = new Promise<Uint8Array>((resolve, reject) => {
			let stopLiveness = () => {};
			const onAbort = () => {
				cleanup();
				clearTimeout(timer);
				this.pending.delete(id);
				cancel();
				reject(abortError(host, procedure, signal));
			};
			const cleanup = () => {
				settled = true;
				stopLiveness();
				signal?.removeEventListener("abort", onAbort);
			};
			const timer = setTimeout(() => {
				cleanup();
				this.pending.delete(id);
				cancel();
				reject(
					hotbedError(ErrorCode.WorkerUnreachable, `${host}: ${procedure} timed out`, {
						retryable: true,
					}),
				);
			}, timeoutMs);
			stopLiveness = this.watchSocketLiveness(
				sock.ws,
				nodeId,
				host,
				Boolean(sock.meta.tunnelPing),
				(err) => {
					if (!this.pending.delete(id)) return;
					clearTimeout(timer);
					cleanup();
					reject(err);
				},
			);
			signal?.addEventListener("abort", onAbort, { once: true });
			this.pending.set(id, {
				kind: "unary",
				nodeId,
				host,
				procedure,
				ws: sock.ws,
				resolve,
				reject,
				timer,
				cleanup,
			});
		});
		// The answer may come (an error) before every message is sent.
		result.catch(() => {});
		try {
			sock.ws.send(
				JSON.stringify({
					type: "rpc_req",
					id,
					procedure,
					body: "",
					stream: false,
					clientStream: true,
				} satisfies TunnelDownMessage),
			);
			for await (const m of reqs) {
				if (settled || !this.pending.has(id)) break;
				sock.ws.send(
					JSON.stringify({
						type: "rpc_send",
						id,
						body: encodeBase64(toBinary(reqSchema, m)),
					} satisfies TunnelDownMessage),
				);
			}
			if (this.pending.has(id)) {
				sock.ws.send(JSON.stringify({ type: "rpc_close_send", id } satisfies TunnelDownMessage));
			}
		} catch (err) {
			const call = this.pending.get(id);
			this.pending.delete(id);
			if (call?.kind === "unary") {
				clearTimeout(call.timer);
				call.cleanup?.();
			}
			cancel();
			if (err instanceof HotbedError) throw err;
			throw hotbedError(
				ErrorCode.WorkerUnreachable,
				`${host}: send over tunnel failed: ${err instanceof Error ? err.message : String(err)}`,
				{ retryable: true },
			);
		}
		return fromBinary(resSchema, await result);
	}

	/**
	 * Opens a pipe to a worker for a client's byte stream: kind "ssh" (its
	 * shell server) or "port" (a port a command of workspace serves on).
	 */
	async openPipe(
		nodeId: string,
		host: string,
		kind: string,
		workspace: string,
		port: number,
		handlers: PipeHandlers,
		reconnectWaitMs?: number,
	): Promise<PipeEnd> {
		const sock = await this.waitForSocket(nodeId, reconnectWaitMs ?? this.reconnectWaitMs);
		if (!sock) {
			throw hotbedError(
				ErrorCode.WorkerUnreachable,
				`${host} has no active controller WebSocket tunnel`,
				{
					retryable: true,
				},
			);
		}
		const id = randomHex(8);
		this.pipes.set(id, { nodeId, ws: sock.ws, ...handlers });
		const sendFrame = (frame: TunnelDownMessage) => sock.ws.send(JSON.stringify(frame));
		try {
			sendFrame({ type: "pipe_open", id, kind, workspace, port });
		} catch (err) {
			this.pipes.delete(id);
			throw hotbedError(
				ErrorCode.WorkerUnreachable,
				`${host}: send over tunnel failed: ${err instanceof Error ? err.message : String(err)}`,
				{ retryable: true },
			);
		}
		return {
			send: (bytes) => {
				if (!this.pipes.has(id)) return;
				try {
					sendFrame({ type: "pipe_data", id, body: encodeBase64(bytes) });
				} catch {
					const pipe = this.pipes.get(id);
					this.pipes.delete(id);
					pipe?.onClose(`${host} went away`);
				}
			},
			close: () => {
				if (!this.pipes.delete(id)) return;
				try {
					sendFrame({ type: "pipe_close", id });
				} catch {
					// ignore
				}
			},
		};
	}

	/**
	 * Serves /ws/pipe?workspace=ID&kind=ssh|port[&port=N]: a client's byte
	 * stream to the workspace's worker, relayed over the worker's tunnel: its
	 * shell server (hotbed shell's ssh; OpenShell's ticket admits it), or a
	 * port a command of the workspace serves on. Binary messages carry the
	 * bytes; one text message, {"type":"opened"}, says the worker's end is
	 * open; the socket closes when either end does, with why if it failed.
	 */
	async servePipe(
		request: Request,
		url: URL,
		hooks: PipeRequestHooks,
		reconnectWaitMs?: number,
	): Promise<Response> {
		if ((request.headers.get("Upgrade") ?? "").toLowerCase() !== "websocket") {
			return new Response("Expected Upgrade: websocket", { status: 426 });
		}
		const refused = await hooks.authorize(request);
		if (refused) return refused;
		const workspace = url.searchParams.get("workspace") ?? "";
		const kind = url.searchParams.get("kind") ?? "";
		const port = Number(url.searchParams.get("port") ?? "0");
		if ((kind !== "ssh" && kind !== "port") || (kind === "port" && !(port > 0 && port < 65536))) {
			return Response.json(
				{
					code: ErrorCode.InvalidArgs,
					message: "kind is ssh, or port with a port from 1 to 65535",
				},
				{ status: 400 },
			);
		}
		let nodeId: string;
		let host: string;
		try {
			({ nodeId, host } = await hooks.locate(workspace));
		} catch (err) {
			return Response.json(fromUnknownError(err).toJSON(), { status: 404 });
		}

		const pair = new WebSocketPair();
		const client = pair[0];
		const server = pair[1];
		server.accept();
		const closeClient = (message: string) => {
			try {
				server.close(message ? 1011 : 1000, message.slice(0, 120));
			} catch {
				// already closed
			}
		};
		let pipe: PipeEnd;
		try {
			pipe = await this.openPipe(
				nodeId,
				host,
				kind,
				workspace,
				port,
				{
					onOpened: () => server.send(JSON.stringify({ type: "opened" })),
					onData: (bytes) => server.send(bytes),
					onClose: closeClient,
				},
				reconnectWaitMs,
			);
		} catch (err) {
			closeClient(fromUnknownError(err).message);
			return new Response(null, { status: 101, webSocket: client });
		}
		// Sent in order, a message's bytes once the one before's are. A frame
		// that fails to send ends the pipe: the client's byte stream has a hole
		// in it, and the chain must not stay rejected for every later frame.
		let sending: Promise<void> = Promise.resolve();
		server.addEventListener("message", (ev) => {
			const data: unknown = ev.data;
			sending = sending
				.then(async () => {
					if (typeof data === "string") pipe.send(TEXT_ENCODER.encode(data));
					else if (data instanceof ArrayBuffer) pipe.send(new Uint8Array(data));
					else if (ArrayBuffer.isView(data))
						pipe.send(new Uint8Array(data.buffer, data.byteOffset, data.byteLength));
					else if (data instanceof Blob) pipe.send(new Uint8Array(await data.arrayBuffer()));
				})
				.catch((err: unknown) => {
					const message = fromUnknownError(err).message;
					console.error(`pipe to ${host} workspace ${workspace}: send failed: ${message}`);
					pipe.close();
					closeClient(`send failed: ${message}`);
				});
		});
		server.addEventListener("close", () => pipe.close());
		server.addEventListener("error", () => pipe.close());
		return new Response(null, { status: 101, webSocket: client });
	}

	private handleHttpProxyMessage(
		ws: WebSocket,
		msg: Extract<
			TunnelUpMessage,
			{ type: "http_res" | "http_res_body" | "http_res_end" | "http_err" }
		>,
	): void {
		const proxy = this.httpProxies.get(msg.id);
		if (!proxy || proxy.ws !== ws) return;

		if (msg.type === "http_res") {
			if (proxy.headersSettled) return;
			proxy.headersSettled = true;
			clearTimeout(proxy.timer);
			const headers = headersFromPairs(msg.headerPairs);
			const status = msg.status || 200;
			const nullBody = isNullBodyStatus(status) || proxy.method === "HEAD";
			const responseInit: ResponseInit & { encodeBody?: "automatic" | "manual" } = {
				status,
				headers,
				...(headers.has("content-encoding") ? { encodeBody: "manual" } : {}),
			};
			if (msg.done) {
				this.httpProxies.delete(msg.id);
				let bodyBytes: Uint8Array = EMPTY_BYTES;
				if (msg.body) {
					try {
						bodyBytes = decodeBase64(msg.body);
					} catch {
						proxy.resolveHeaders(
							Response.json(
								{
									code: ErrorCode.Internal,
									message: "worker tunnel sent invalid base64 HTTP response body",
								},
								{ status: 502 },
							),
						);
						return;
					}
				}
				proxy.resolveHeaders(new Response(nullBody ? null : bodyBytes, responseInit));
				return;
			}
			if (msg.body) {
				let initial: Uint8Array;
				try {
					initial = decodeBase64(msg.body);
				} catch {
					this.httpProxies.delete(msg.id);
					try {
						ws.send(
							JSON.stringify({ type: "http_cancel", id: msg.id } satisfies TunnelDownMessage),
						);
					} catch {
						// ignore
					}
					proxy.resolveHeaders(
						Response.json(
							{
								code: ErrorCode.Internal,
								message: "worker tunnel sent invalid base64 HTTP response body",
							},
							{ status: 502 },
						),
					);
					return;
				}
				if (initial.byteLength > 0) {
					proxy.queue.push(initial);
				}
			}
			let unacked = 0;
			const stream = new ReadableStream<Uint8Array>({
				pull: async (controller) => {
					while (true) {
						const chunk = proxy.queue.shift();
						if (chunk !== undefined) {
							controller.enqueue(chunk);
							unacked += chunk.byteLength;
							if (unacked >= HTTP_PROXY_ACK_BYTES && !proxy.done) {
								try {
									proxy.ws.send(
										JSON.stringify({
											type: "http_ack",
											id: msg.id,
											bytes: unacked,
										} satisfies TunnelDownMessage),
									);
								} catch {
									// socket gone
								}
								unacked = 0;
							}
							return;
						}
						if (proxy.error) {
							controller.error(proxy.error);
							return;
						}
						if (proxy.done) {
							controller.close();
							return;
						}
						await new Promise<void>((resolve) => {
							proxy.notify = resolve;
						});
					}
				},
				cancel: () => {
					if (this.httpProxies.delete(msg.id)) {
						try {
							proxy.ws.send(
								JSON.stringify({ type: "http_cancel", id: msg.id } satisfies TunnelDownMessage),
							);
						} catch {
							// ignore
						}
					}
					proxy.done = true;
					const notify = proxy.notify;
					proxy.notify = null;
					notify?.();
				},
			});
			proxy.resolveHeaders(new Response(nullBody ? null : stream, responseInit));
			return;
		}

		if (msg.type === "http_res_body") {
			let chunk: Uint8Array;
			try {
				chunk = decodeBase64(msg.body);
			} catch {
				chunk = new Uint8Array(0);
			}
			if (proxy.queue.bytes + chunk.byteLength > MAX_STREAM_QUEUE_BYTES) {
				proxy.error = hotbedError(
					ErrorCode.Internal,
					"proxy response stream exceeded controller buffer limit",
					{ retryable: true },
				);
				proxy.done = true;
				this.httpProxies.delete(msg.id);
				try {
					ws.send(JSON.stringify({ type: "http_cancel", id: msg.id } satisfies TunnelDownMessage));
				} catch {
					// ignore
				}
				const notify = proxy.notify;
				proxy.notify = null;
				notify?.();
				return;
			}
			if (chunk.byteLength > 0) {
				proxy.queue.push(chunk);
				const notify = proxy.notify;
				proxy.notify = null;
				notify?.();
			}
			return;
		}

		if (msg.type === "http_res_end") {
			proxy.done = true;
			this.httpProxies.delete(msg.id);
			const notify = proxy.notify;
			proxy.notify = null;
			notify?.();
			return;
		}

		if (msg.type === "http_err") {
			this.httpProxies.delete(msg.id);
			clearTimeout(proxy.timer);
			const status = msg.status || 502;
			const message = msg.message || "upstream proxy error";
			if (!proxy.headersSettled) {
				proxy.headersSettled = true;
				proxy.resolveHeaders(
					Response.json({ code: msg.code || ErrorCode.WorkerUnreachable, message }, { status }),
				);
			} else {
				proxy.error = new Error(message);
				proxy.done = true;
				const notify = proxy.notify;
				proxy.notify = null;
				notify?.();
			}
		}
	}

	private handleWsProxyMessage(
		ws: WebSocket,
		msg: Extract<TunnelUpMessage, { type: "ws_opened" | "ws_err" | "ws_msg" | "ws_close" }>,
	): void {
		const wsp = this.wsProxies.get(msg.id);
		if (!wsp || wsp.ws !== ws) return;

		if (msg.type === "ws_opened") {
			if (wsp.opened) return;
			wsp.opened = true;
			clearTimeout(wsp.timer);
			const pair = new WebSocketPair();
			const client = pair[0];
			const server = pair[1];
			server.accept();
			wsp.clientServer = server;

			const sendChunkedToWorker = (data: string | Uint8Array) => {
				if (!this.wsProxies.has(msg.id)) return;
				try {
					if (typeof data === "string") {
						if (data.length === 0) {
							ws.send(
								JSON.stringify({
									type: "ws_msg",
									id: msg.id,
									binary: false,
									body: "",
								} satisfies TunnelDownMessage),
							);
							return;
						}
						for (let off = 0; off < data.length;) {
							let end = Math.min(off + WS_PROXY_TEXT_CHUNK_CHARS, data.length);
							if (end < data.length) {
								const codeUnit = data.charCodeAt(end - 1);
								if (codeUnit >= 0xd800 && codeUnit <= 0xdbff && end > off + 1) {
									end--;
								}
							}
							ws.send(
								JSON.stringify({
									type: "ws_msg",
									id: msg.id,
									binary: false,
									body: data.slice(off, end),
									more: end < data.length,
								} satisfies TunnelDownMessage),
							);
							off = end;
						}
						return;
					}
					if (data.byteLength === 0) {
						ws.send(
							JSON.stringify({
								type: "ws_msg",
								id: msg.id,
								binary: true,
								body: "",
							} satisfies TunnelDownMessage),
						);
						return;
					}
					for (let off = 0; off < data.byteLength; off += WS_PROXY_BINARY_CHUNK_BYTES) {
						const end = Math.min(off + WS_PROXY_BINARY_CHUNK_BYTES, data.byteLength);
						ws.send(
							JSON.stringify({
								type: "ws_msg",
								id: msg.id,
								binary: true,
								body: encodeBase64(data.subarray(off, end)),
								more: end < data.byteLength,
							} satisfies TunnelDownMessage),
						);
					}
				} catch {
					this.wsProxies.delete(msg.id);
					try {
						server.close(1011, "worker tunnel closed");
					} catch {
						// already closed
					}
				}
			};

			let sending: Promise<void> | null = null;
			server.addEventListener("message", (ev) => {
				const data: unknown = ev.data;
				// Fast path for non-Blob frames (interactive terminal keystrokes):
				// forward synchronously without allocating a Promise chain per frame.
				if (sending === null && !(data instanceof Blob)) {
					if (typeof data === "string") sendChunkedToWorker(data);
					else if (data instanceof ArrayBuffer) sendChunkedToWorker(new Uint8Array(data));
					else if (ArrayBuffer.isView(data))
						sendChunkedToWorker(new Uint8Array(data.buffer, data.byteOffset, data.byteLength));
					return;
				}
				const prev = sending ?? Promise.resolve();
				const next = prev
					.then(async () => {
						if (typeof data === "string") sendChunkedToWorker(data);
						else if (data instanceof ArrayBuffer) sendChunkedToWorker(new Uint8Array(data));
						else if (ArrayBuffer.isView(data))
							sendChunkedToWorker(new Uint8Array(data.buffer, data.byteOffset, data.byteLength));
						else if (data instanceof Blob)
							sendChunkedToWorker(new Uint8Array(await data.arrayBuffer()));
					})
					.catch(() => {
						this.wsProxies.delete(msg.id);
						try {
							server.close(1011, "send failed");
						} catch {
							// ignore
						}
					})
					.finally(() => {
						if (sending === next) sending = null;
					});
				sending = next;
			});
			const closeUpstream = (code?: number, reason?: string) => {
				if (!this.wsProxies.delete(msg.id)) return;
				try {
					ws.send(
						JSON.stringify({
							type: "ws_close",
							id: msg.id,
							closeCode: validWsCloseCode(code),
							closeReason: (reason ?? "").slice(0, 120),
						} satisfies TunnelDownMessage),
					);
				} catch {
					// ignore
				}
			};
			server.addEventListener("close", (ev) => closeUpstream(ev.code, ev.reason));
			server.addEventListener("error", () => closeUpstream(1011, "client socket error"));

			const headers = headersFromPairs(msg.headerPairs);
			if (msg.protocol) {
				headers.set("Sec-WebSocket-Protocol", msg.protocol);
			}
			wsp.resolveOpen(new Response(null, { status: 101, webSocket: client, headers }));
			return;
		}

		if (msg.type === "ws_err") {
			this.wsProxies.delete(msg.id);
			clearTimeout(wsp.timer);
			if (wsp.opened) return;
			wsp.opened = true;
			const status = msg.status || 502;
			const headers = headersFromPairs(msg.headerPairs);
			let bodyBytes: Uint8Array | null = null;
			if (msg.body) {
				try {
					bodyBytes = decodeBase64(msg.body);
				} catch {
					bodyBytes = null;
				}
			}
			if (bodyBytes && bodyBytes.byteLength > 0) {
				wsp.resolveOpen(new Response(bodyBytes, { status, headers }));
			} else {
				wsp.resolveOpen(
					Response.json(
						{
							code: status === 404 ? ErrorCode.NotFound : ErrorCode.WorkerUnreachable,
							message: msg.message || "upstream WebSocket upgrade failed",
						},
						{ status, headers },
					),
				);
			}
			return;
		}

		if (msg.type === "ws_msg") {
			const server = wsp.clientServer;
			if (!server) return;
			if (msg.more) {
				if (!wsp.accumulating) {
					wsp.accumulating = true;
					wsp.accumBinary = Boolean(msg.binary);
					wsp.accumText = "";
					wsp.accumBytes = [];
				}
				if (wsp.accumBinary) {
					try {
						wsp.accumBytes!.push(decodeBase64(msg.body));
					} catch {
						this.wsProxies.delete(msg.id);
						try {
							server.close(1011, "invalid base64 payload");
						} catch {
							// already closed
						}
						try {
							ws.send(
								JSON.stringify({
									type: "ws_close",
									id: msg.id,
									closeCode: 1011,
									closeReason: "invalid base64 payload",
								} satisfies TunnelDownMessage),
							);
						} catch {
							// ignore
						}
						return;
					}
				} else {
					wsp.accumText = (wsp.accumText ?? "") + msg.body;
				}
				return;
			}
			try {
				if (wsp.accumulating) {
					wsp.accumulating = false;
					if (wsp.accumBinary) {
						const parts = wsp.accumBytes ?? [];
						parts.push(decodeBase64(msg.body));
						wsp.accumBytes = undefined;
						server.send(concatBytes(parts));
					} else {
						const full = (wsp.accumText ?? "") + msg.body;
						wsp.accumText = undefined;
						server.send(full);
					}
				} else if (msg.binary) {
					server.send(decodeBase64(msg.body));
				} else {
					server.send(msg.body);
				}
			} catch {
				this.wsProxies.delete(msg.id);
				try {
					server.close(1011, "proxy send failed");
				} catch {
					// already closed
				}
				try {
					ws.send(
						JSON.stringify({
							type: "ws_close",
							id: msg.id,
							closeCode: 1011,
							closeReason: "client closed",
						} satisfies TunnelDownMessage),
					);
				} catch {
					// ignore
				}
			}
			return;
		}

		if (msg.type === "ws_close") {
			this.wsProxies.delete(msg.id);
			clearTimeout(wsp.timer);
			if (!wsp.opened) {
				wsp.opened = true;
				wsp.resolveOpen(
					Response.json(
						{
							code: ErrorCode.WorkerUnreachable,
							message: msg.closeReason || "upstream closed during handshake",
						},
						{ status: 502 },
					),
				);
				return;
			}
			if (wsp.clientServer) {
				try {
					wsp.clientServer.close(
						validWsCloseCode(msg.closeCode),
						(msg.closeReason ?? "").slice(0, 120),
					);
				} catch {
					// already closed
				}
			}
		}
	}

	/**
	 * Serves ALL /proxy/{workspace}/{port}/* — both standard HTTP requests and
	 * WebSocket upgrades — routed over the workspace's worker tunnel to
	 * guestd.DialTCP(port).
	 */
	async serveProxy(
		request: Request,
		url: URL,
		hooks: ProxyRequestHooks,
		reconnectWaitMs?: number,
	): Promise<Response> {
		const refused = await hooks.authorize(request);
		if (refused) return refused;

		const parsed = parseProxyPath(url.pathname, url.search);
		if (!parsed) {
			return Response.json(
				{
					code: ErrorCode.InvalidArgs,
					message: "proxy path must be /proxy/{workspace}/{port}[/...]",
				},
				{ status: 400 },
			);
		}

		let nodeId: string;
		let host: string;
		let supportsHttpProxy: boolean;
		try {
			({ nodeId, host, supportsHttpProxy } = await hooks.locate(parsed.workspace));
		} catch (err) {
			const he = fromUnknownError(err);
			return Response.json(he.toJSON(), {
				status: he.code === ErrorCode.NotFound ? 404 : 500,
			});
		}

		if (!supportsHttpProxy) {
			return Response.json(
				{
					code: ErrorCode.PlatformNotSupported,
					message: `worker ${host} does not support HTTP/WebSocket port proxying yet (upgrade worker)`,
				},
				{ status: 503 },
			);
		}

		const sock = await this.waitForSocket(nodeId, reconnectWaitMs ?? this.reconnectWaitMs);
		if (!sock) {
			return Response.json(
				{
					code: ErrorCode.WorkerUnreachable,
					message: `${host} has no active controller WebSocket tunnel`,
				},
				{ status: 503 },
			);
		}

		const isWs = (request.headers.get("Upgrade") ?? "").toLowerCase() === "websocket";
		if (isWs) {
			return this.serveWsProxy(sock.ws, nodeId, host, parsed, request);
		}
		return this.serveHttpProxy(sock.ws, nodeId, host, parsed, request);
	}

	private async serveHttpProxy(
		ws: WebSocket,
		nodeId: string,
		host: string,
		parsed: { workspace: string; port: number; upstreamPath: string },
		request: Request,
	): Promise<Response> {
		const id = randomHex(8);
		const headers = sanitizeProxyHeaders(request, false);
		const method = request.method || "GET";
		const mayHaveBody = method !== "GET" && method !== "HEAD" && request.body !== null;

		let inlineBody: string | undefined;
		let streamBody = false;
		if (mayHaveBody) {
			const clHeader = request.headers.get("Content-Length");
			const cl = clHeader !== null ? Number(clHeader) : Number.NaN;
			if (Number.isFinite(cl) && cl >= 0 && cl <= HTTP_PROXY_CHUNK_BYTES) {
				const buf = new Uint8Array(await request.arrayBuffer());
				if (buf.byteLength > 0) {
					inlineBody = encodeBase64(buf);
				}
			} else {
				streamBody = true;
			}
		}

		const responsePromise = new Promise<Response>((resolve, reject) => {
			const timer = setTimeout(() => {
				const cur = this.httpProxies.get(id);
				if (!cur || cur.headersSettled) return;
				cur.headersSettled = true;
				this.httpProxies.delete(id);
				try {
					ws.send(JSON.stringify({ type: "http_cancel", id } satisfies TunnelDownMessage));
				} catch {
					// ignore
				}
				resolve(
					Response.json(
						{
							code: ErrorCode.WorkerUnreachable,
							message: `${host}: upstream HTTP proxy timed out`,
						},
						{ status: 504 },
					),
				);
			}, HTTP_PROXY_HEADERS_TIMEOUT_MS);

			this.httpProxies.set(id, {
				nodeId,
				host,
				ws,
				headersSettled: false,
				resolveHeaders: resolve,
				rejectHeaders: reject,
				timer,
				queue: new ByteChunkQueue(),
				done: false,
				error: null,
				notify: null,
				method,
			});
		});

		try {
			ws.send(
				JSON.stringify({
					type: "http_req",
					id,
					workspace: parsed.workspace,
					port: parsed.port,
					method,
					path: parsed.upstreamPath,
					headers,
					body: inlineBody,
					hasBody: streamBody,
					window: HTTP_PROXY_WINDOW_BYTES,
				} satisfies TunnelDownMessage),
			);
		} catch (err) {
			const cur = this.httpProxies.get(id);
			this.httpProxies.delete(id);
			if (cur) clearTimeout(cur.timer);
			return Response.json(
				{
					code: ErrorCode.WorkerUnreachable,
					message: `${host}: send over tunnel failed: ${err instanceof Error ? err.message : String(err)}`,
				},
				{ status: 502 },
			);
		}

		if (streamBody && request.body) {
			const reader = request.body.getReader();
			// Pump request body concurrently so an early error response (401/413)
			// resolves without deadlocking on the body stream.
			void (async () => {
				try {
					while (this.httpProxies.has(id)) {
						const { done, value } = await reader.read();
						if (done) break;
						if (!value || value.byteLength === 0) continue;
						for (let off = 0; off < value.byteLength; off += HTTP_PROXY_CHUNK_BYTES) {
							if (!this.httpProxies.has(id)) break;
							const chunk = value.subarray(
								off,
								Math.min(off + HTTP_PROXY_CHUNK_BYTES, value.byteLength),
							);
							ws.send(
								JSON.stringify({
									type: "http_req_body",
									id,
									body: encodeBase64(chunk),
								} satisfies TunnelDownMessage),
							);
						}
					}
					if (this.httpProxies.has(id)) {
						ws.send(JSON.stringify({ type: "http_req_end", id } satisfies TunnelDownMessage));
					}
				} catch {
					if (this.httpProxies.has(id)) {
						try {
							ws.send(JSON.stringify({ type: "http_cancel", id } satisfies TunnelDownMessage));
						} catch {
							// ignore
						}
					}
				} finally {
					try {
						reader.releaseLock();
					} catch {
						// ignore
					}
				}
			})();
		}

		try {
			return await responsePromise;
		} catch (err) {
			const he = fromUnknownError(err);
			return Response.json(he.toJSON(), { status: 502 });
		}
	}

	private async serveWsProxy(
		ws: WebSocket,
		nodeId: string,
		host: string,
		parsed: { workspace: string; port: number; upstreamPath: string },
		request: Request,
	): Promise<Response> {
		const id = randomHex(8);
		const headers = sanitizeProxyHeaders(request, true);
		const rawProto = request.headers.get("Sec-WebSocket-Protocol") ?? "";
		const protocols = rawProto
			.split(",")
			.map((p) => p.trim())
			.filter((p) => p.length > 0);

		const openPromise = new Promise<Response>((resolve, reject) => {
			const timer = setTimeout(() => {
				const cur = this.wsProxies.get(id);
				if (!cur || cur.opened) return;
				cur.opened = true;
				this.wsProxies.delete(id);
				try {
					ws.send(
						JSON.stringify({
							type: "ws_close",
							id,
							closeCode: 1011,
							closeReason: "handshake timeout",
						} satisfies TunnelDownMessage),
					);
				} catch {
					// ignore
				}
				resolve(
					Response.json(
						{
							code: ErrorCode.WorkerUnreachable,
							message: `${host}: upstream WebSocket handshake timed out`,
						},
						{ status: 504 },
					),
				);
			}, WS_PROXY_OPEN_TIMEOUT_MS);

			this.wsProxies.set(id, {
				nodeId,
				host,
				ws,
				opened: false,
				resolveOpen: resolve,
				rejectOpen: reject,
				timer,
			});
		});

		try {
			ws.send(
				JSON.stringify({
					type: "ws_open",
					id,
					workspace: parsed.workspace,
					port: parsed.port,
					path: parsed.upstreamPath,
					headers,
					protocols: protocols.length > 0 ? protocols : undefined,
				} satisfies TunnelDownMessage),
			);
		} catch (err) {
			const cur = this.wsProxies.get(id);
			this.wsProxies.delete(id);
			if (cur) clearTimeout(cur.timer);
			return Response.json(
				{
					code: ErrorCode.WorkerUnreachable,
					message: `${host}: send over tunnel failed: ${err instanceof Error ? err.message : String(err)}`,
				},
				{ status: 502 },
			);
		}

		try {
			return await openPromise;
		} catch (err) {
			const he = fromUnknownError(err);
			return Response.json(he.toJSON(), { status: 502 });
		}
	}
}
