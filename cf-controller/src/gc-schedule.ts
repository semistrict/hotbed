// What the controller's embedded bucket collector (collector.ts) runs on, named once for
// cloudflare.config.ts's bindings and triggers and for what /api/gc/status reports. Pure: the
// config imports it.

/** The bucket every node's cladefs daemon keeps its cells in. */
export const GC_BUCKET_NAME = "hotbed-cladefs";
/** The queue a sweep fans out on, one message a cell. */
export const GC_QUEUE_NAME = "hotbed-gc-cells";
/** When a sweep runs: the controller's only cron trigger (once daily at 04:00 UTC). */
export const GC_SCHEDULE = "0 4 * * *";
