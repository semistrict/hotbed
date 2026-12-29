import { Code, ConnectError, type Interceptor } from "@connectrpc/connect";
import { codeToHttpStatus, errorToJson } from "@connectrpc/connect/protocol-connect";
import { create } from "@bufbuild/protobuf";
import { ErrorInfoSchema } from "./gen/hotbed/v1/hotbed_pb.ts";

export const ErrorCode = {
	InvalidArgs: "INVALID_ARGS",
	AlreadyInitialized: "ALREADY_INITIALIZED",
	NotInitialized: "NOT_INITIALIZED",
	ControllerUnreachable: "CONTROLLER_UNREACHABLE",
	NotAuthorized: "NOT_AUTHORIZED",
	NotJoined: "NOT_JOINED",
	ClusterMismatch: "CLUSTER_MISMATCH",
	PlatformNotSupported: "PLATFORM_NOT_SUPPORTED",
	NotFound: "NOT_FOUND",
	Conflict: "CONFLICT",
	RepoUnreachable: "REPO_UNREACHABLE",
	WorkspaceFailed: "WORKSPACE_FAILED",
	StepFailed: "STEP_FAILED",
	StepNotIdempotent: "STEP_NOT_IDEMPOTENT",
	SyncRefused: "SYNC_REFUSED",
	WorkerUnreachable: "WORKER_UNREACHABLE",
	NodesBusy: "NODES_BUSY",
	CommandStopped: "COMMAND_STOPPED",
	/** A cloud provider (Vultr) refused or failed a call: out of stock, a bad key, its API down. */
	ProviderFailed: "PROVIDER_FAILED",
	Internal: "INTERNAL",
} as const;

export type HotbedErrorCode = (typeof ErrorCode)[keyof typeof ErrorCode];

export class HotbedError extends Error {
	readonly code: HotbedErrorCode;
	suggestion: string;
	retryable: boolean;

	constructor(
		code: HotbedErrorCode,
		message: string,
		opts?: { suggestion?: string; retryable?: boolean },
	) {
		super(message);
		this.name = "HotbedError";
		this.code = code;
		this.suggestion = opts?.suggestion ?? "";
		this.retryable = opts?.retryable ?? false;
	}

	withSuggestion(suggestion: string): this {
		this.suggestion = suggestion;
		return this;
	}

	toJSON() {
		return {
			code: this.code,
			message: this.message,
			...(this.suggestion ? { suggestion: this.suggestion } : {}),
			retryable: this.retryable,
		};
	}
}

export function hotbedError(
	code: HotbedErrorCode,
	message: string,
	opts?: { suggestion?: string; retryable?: boolean },
): HotbedError {
	return new HotbedError(code, message, opts);
}

export function connectCodeFor(code: HotbedErrorCode): Code {
	switch (code) {
		case ErrorCode.InvalidArgs:
			return Code.InvalidArgument;
		case ErrorCode.NotAuthorized:
			return Code.PermissionDenied;
		case ErrorCode.NotFound:
			return Code.NotFound;
		case ErrorCode.Conflict:
		case ErrorCode.AlreadyInitialized:
			return Code.AlreadyExists;
		case ErrorCode.NotJoined:
		case ErrorCode.ClusterMismatch:
		case ErrorCode.SyncRefused:
		case ErrorCode.NotInitialized:
			return Code.FailedPrecondition;
		case ErrorCode.RepoUnreachable:
		case ErrorCode.WorkerUnreachable:
		case ErrorCode.NodesBusy:
		case ErrorCode.ControllerUnreachable:
		case ErrorCode.ProviderFailed:
			return Code.Unavailable;
		case ErrorCode.PlatformNotSupported:
			return Code.Unimplemented;
		case ErrorCode.CommandStopped:
			return Code.Aborted;
		default:
			return Code.Internal;
	}
}

export function isRetryableDurableObjectError(err: unknown): boolean {
	if (!err || typeof err !== "object") return false;
	const rec = err as { retryable?: unknown; overloaded?: unknown };
	if (rec.retryable === true || rec.overloaded === true) return true;
	const msg = err instanceof Error ? err.message : "";
	return (
		/durable object.*(reset|code (?:was|has been) updated|overloaded|restarted)/i.test(msg) ||
		/network connection lost/i.test(msg)
	);
}

export function fromUnknownError(err: unknown): HotbedError {
	if (err instanceof HotbedError) {
		return err;
	}
	if (err instanceof ConnectError) {
		for (const d of err.findDetails(ErrorInfoSchema)) {
			return new HotbedError(d.code as HotbedErrorCode, err.rawMessage, {
				suggestion: d.suggestion,
				retryable: d.retryable,
			});
		}
		if (err.code === Code.Unavailable || err.code === Code.DeadlineExceeded) {
			return new HotbedError(ErrorCode.WorkerUnreachable, err.rawMessage, {
				retryable: true,
			});
		}
		if (err.code === Code.PermissionDenied || err.code === Code.Unauthenticated) {
			return new HotbedError(ErrorCode.NotAuthorized, err.rawMessage);
		}
		if (err.code === Code.NotFound) {
			return new HotbedError(ErrorCode.NotFound, err.rawMessage);
		}
		if (err.code === Code.InvalidArgument) {
			return new HotbedError(ErrorCode.InvalidArgs, err.rawMessage);
		}
		if (err.code === Code.AlreadyExists) {
			return new HotbedError(ErrorCode.Conflict, err.rawMessage);
		}
		if (isRetryableDurableObjectError(err)) {
			return new HotbedError(ErrorCode.ControllerUnreachable, err.rawMessage, {
				retryable: true,
			});
		}
		return new HotbedError(ErrorCode.Internal, err.rawMessage);
	}
	if (err instanceof Error) {
		if (isRetryableDurableObjectError(err)) {
			return new HotbedError(ErrorCode.ControllerUnreachable, err.message, {
				retryable: true,
			});
		}
		return new HotbedError(ErrorCode.Internal, err.message);
	}
	return new HotbedError(ErrorCode.Internal, String(err));
}

export function codeOf(err: unknown): HotbedErrorCode | "" {
	if (!err) return "";
	return fromUnknownError(err).code;
}

export function toConnectError(err: unknown): ConnectError {
	if (err instanceof ConnectError && err.code === Code.Unimplemented) {
		return err;
	}
	const he = fromUnknownError(err);
	const detail = create(ErrorInfoSchema, {
		code: he.code,
		suggestion: he.suggestion,
		retryable: he.retryable,
	});
	return new ConnectError(he.message, connectCodeFor(he.code), undefined, [
		{ desc: ErrorInfoSchema, value: detail },
	]);
}

/**
 * err as a Connect unary error response carrying its hotbed.v1.ErrorInfo,
 * for a gate in front of the Connect router (edge routing, DO auth), so Go
 * clients (`api.FromConnect`) and connect-web decode the HotbedError and its
 * HTTP status agrees with the code (`connectCodeFor`).
 */
export function connectErrorResponse(err: unknown, headers?: HeadersInit): Response {
	const ce = toConnectError(err);
	const h = new Headers(headers);
	h.set("Content-Type", "application/json");
	return new Response(JSON.stringify(errorToJson(ce, undefined)), {
		status: codeToHttpStatus(ce.code),
		headers: h,
	});
}

export function fromWorkerError(host: string, err: unknown): HotbedError {
	const he = fromUnknownError(err);
	if (he.code === ErrorCode.ControllerUnreachable) {
		return new HotbedError(ErrorCode.WorkerUnreachable, `${host}: ${he.message}`, {
			retryable: true,
		});
	}
	if (he.code === ErrorCode.WorkerUnreachable && !he.retryable) {
		return new HotbedError(ErrorCode.WorkerUnreachable, he.message, {
			suggestion: he.suggestion,
			retryable: true,
		});
	}
	return he;
}

export const hotbedErrorInterceptor: Interceptor = (next) => async (req) => {
	try {
		const res = await next(req);
		if (res.stream) {
			const original = res.message;
			return {
				...res,
				message: (async function* () {
					try {
						for await (const msg of original) {
							yield msg;
						}
					} catch (err) {
						throw toConnectError(err);
					}
				})(),
			};
		}
		return res;
	} catch (err) {
		throw toConnectError(err);
	}
};
