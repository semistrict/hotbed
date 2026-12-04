import { create } from "@bufbuild/protobuf";
import type { ServiceImpl } from "@connectrpc/connect";
import { isOrgAdminCaller } from "../auth.ts";
import { getCaller } from "../connect-adapter.ts";
import type { ControllerContext } from "../context.ts";
import { ErrorCode, hotbedError } from "../errors.ts";
import { GC_BUCKET_NAME } from "../gc-schedule.ts";
import {
	REAPIService,
	SweepREAPICacheResponseSchema,
	type WorkerREAPIConfig,
} from "../gen/hotbed/v1/hotbed_pb.ts";
import { DEFAULT_REAPI_R2_PREFIX, DEFAULT_REAPI_TTL_DAYS, sweepReapiCache } from "../reapi-gc.ts";
import type { REAPIScheduler } from "../reapi-scheduler.ts";

function clusterReapiDefaults(ctrl: ControllerContext): {
	bucket: string;
	prefix: string;
	ttlDays: number;
} {
	const defaults: WorkerREAPIConfig | undefined = ctrl.store.workerConfigs.get("")?.reapi;
	const bucket = defaults?.r2Bucket?.trim() || GC_BUCKET_NAME;
	const prefix = defaults?.r2Prefix?.trim() || DEFAULT_REAPI_R2_PREFIX;
	const ttlDays =
		defaults?.cacheTtlDays && defaults.cacheTtlDays > 0
			? defaults.cacheTtlDays
			: DEFAULT_REAPI_TTL_DAYS;
	return { bucket, prefix, ttlDays };
}

export function createREAPIService(
	ctrl: ControllerContext,
	scheduler: REAPIScheduler,
	gcBucket?: R2Bucket,
): ServiceImpl<typeof REAPIService> {
	return {
		getREAPIStatus() {
			const { bucket, prefix, ttlDays } = clusterReapiDefaults(ctrl);
			return scheduler.status(ctrl, bucket, prefix, ttlDays);
		},

		async sweepREAPICache(req, ctx) {
			const caller = getCaller(ctx.values);
			if (!isOrgAdminCaller(caller)) {
				throw hotbedError(
					ErrorCode.NotAuthorized,
					"only organization admins may sweep the cluster REAPI R2 cache",
				);
			}
			const { bucket, prefix, ttlDays } = clusterReapiDefaults(ctrl);
			const res = await sweepReapiCache(gcBucket, {
				prefix,
				maxAgeDays: req.maxAgeDays > 0 ? req.maxAgeDays : ttlDays,
				dryRun: req.dryRun,
				maxObjects: req.maxObjects > 0 ? req.maxObjects : undefined,
				nowMs: ctrl.now(),
			});
			return create(SweepREAPICacheResponseSchema, {
				dryRun: res.dryRun,
				bucket,
				prefix: res.prefix,
				maxAgeDays: res.maxAgeDays,
				scannedObjects: BigInt(res.scannedObjects),
				scannedBytes: BigInt(res.scannedBytes),
				deletedObjects: BigInt(res.deletedObjects),
				deletedBytes: BigInt(res.deletedBytes),
				truncated: res.truncated,
			});
		},

		async dispatchREAPIAction(req, ctx) {
			return scheduler.dispatch(ctrl, req, ctx.signal);
		},
	};
}
