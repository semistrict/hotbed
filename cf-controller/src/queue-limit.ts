import type { CommandLimits } from "./gen/hotbed/v1/hotbed_pb.ts";
import { ErrorCode, hotbedError, type HotbedError } from "./errors.ts";

/** How long anything queues for capacity unless it asks for longer (the worker's maxQueueWait). */
export const DEFAULT_QUEUE_LIMIT_MS = 15 * 60_000;

/**
 * The longest limits lets a run queue: the default, or its queue limit when
 * longer (matching the worker's commandQueueLimit).
 */
export function queueLimitMs(limits: CommandLimits | undefined): number {
	return Math.max(DEFAULT_QUEUE_LIMIT_MS, Number(limits?.queueLimitSeconds ?? 0n) * 1000);
}

/** A limit as Go's formatQueueLimit writes it: 15m, 1h30m, 6h. */
function formatQueueLimit(ms: number): string {
	const total = Math.round(ms / 1000);
	const parts: Array<[number, string]> = [
		[Math.floor(total / 3600), "h"],
		[Math.floor((total % 3600) / 60), "m"],
		[total % 60, "s"],
	];
	return (
		parts
			.filter(([n]) => n > 0)
			.map(([n, unit]) => `${n}${unit}`)
			.join("") || "0s"
	);
}

/** Why a run that found no room within its limit was given up (api.QueueExpiredReasonFor). */
export function queueExpiredError(limitMs: number): HotbedError {
	return hotbedError(
		ErrorCode.Internal,
		`cancelled: nothing can queue for more than ${formatQueueLimit(limitMs)}`,
	);
}
