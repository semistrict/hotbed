import { create } from "@bufbuild/protobuf";
import { WORKER_RPC_TIMEOUT_MS, type ControllerContext } from "../context.ts";
import { ErrorCode, hotbedError } from "../errors.ts";
import {
	ReadKeptLogRequestSchema,
	ReadKeptLogResponseSchema,
	WriteKeptLogRequestSchema,
	WriteKeptLogResponseSchema,
} from "../gen/hotbed/v1/hotbed_pb.ts";

/** How much of a kept log may be left to copy once its run is paused. */
const KEPT_LOG_LEFT_BYTES = 1n << 20n;
/** How often a log that grows as fast as it is copied is gone after before then. */
const KEPT_LOG_PASSES = 5;

/**
 * Copies the kept logs (KeptOutput) of the commands of a workspace that moves
 * from `source` to `target`: only the worker has all of one, so what is not
 * copied is lost. Most of each goes ahead, before the workspace is frozen, as
 * its disk and memory do, and what it got since after.
 */
export class KeptLogCopies {
	/** How much of each command's log `target` has. */
	private readonly copied = new Map<string, bigint>();

	constructor(
		private readonly ctrl: ControllerContext,
		private readonly source: { id: string; host: string },
		private readonly target: { id: string; host: string },
		private readonly signal: AbortSignal | undefined,
	) {}

	/** Copies what `commandIds`' logs have, until little is left of them. */
	async copyAhead(commandIds: string[]): Promise<void> {
		for (const id of commandIds) {
			for (let pass = 0; pass < KEPT_LOG_PASSES; pass++) {
				if ((await this.copy(id)) <= KEPT_LOG_LEFT_BYTES) break;
			}
		}
	}

	/** Copies the rest of a frozen command's log, which is `size` bytes. */
	async finish(commandId: string, size: bigint): Promise<void> {
		await this.copy(commandId);
		const copied = this.copied.get(commandId) ?? 0n;
		if (copied !== size) {
			throw hotbedError(
				ErrorCode.Internal,
				`copied ${copied} of the ${size} bytes command ${commandId} kept of its output to ${this.target.host}: migration aborted`,
				{ retryable: true },
			);
		}
	}

	/** Copies a log up to the size it had at first, and says how much it grew since. */
	private async copy(commandId: string): Promise<bigint> {
		let end: bigint | undefined;
		for (;;) {
			const offset = this.copied.get(commandId) ?? 0n;
			const part = await this.ctrl.tunnel.callUnary(
				this.source.id,
				this.source.host,
				"/hotbed.v1.WorkspaceService/ReadKeptLog",
				ReadKeptLogRequestSchema,
				create(ReadKeptLogRequestSchema, { commandId, offset }),
				ReadKeptLogResponseSchema,
				WORKER_RPC_TIMEOUT_MS,
				this.signal,
			);
			end ??= part.size;
			const last = part.chunks.at(-1);
			if (!last) return part.size - offset;
			await this.ctrl.tunnel.callUnary(
				this.target.id,
				this.target.host,
				"/hotbed.v1.WorkspaceService/WriteKeptLog",
				WriteKeptLogRequestSchema,
				create(WriteKeptLogRequestSchema, { commandId, chunks: part.chunks }),
				WriteKeptLogResponseSchema,
				WORKER_RPC_TIMEOUT_MS,
				this.signal,
			);
			this.copied.set(commandId, last.nextOffset);
			if (last.nextOffset >= end) return part.size - last.nextOffset;
		}
	}
}
