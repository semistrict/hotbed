export interface DurationSample {
	conclusion: string;
	durationMs: number;
}

export interface JobDurationSample extends DurationSample {
	jobKey: string;
	name: string;
}

export interface TimingJobInput {
	id: string;
	jobKey: string;
	name: string;
	layer: number;
	status: string;
	needs: string[];
	startedAt: number;
	durationMs: number;
}

export interface RunTimingEstimate {
	jobEstimatedMs: Map<string, number>;
	estimatedTotalMs: number;
	estimatedRemainingMs: number;
	estimatedEndAt: number;
}

/**
 * Computes median duration from completed samples, preferring `success` samples
 * when present so fast early failures don't distort ETAs.
 */
export function medianDurationMs(samples: readonly DurationSample[]): number {
	const valid = samples.filter((s) => Number.isFinite(s.durationMs) && s.durationMs > 0);
	if (valid.length === 0) return 0;
	const ok = valid.filter((s) => s.conclusion === "success");
	const pool = ok.length > 0 ? ok : valid;
	const sorted = pool.map((s) => s.durationMs).sort((a, b) => a - b);
	const mid = Math.floor(sorted.length / 2);
	if (sorted.length % 2 === 1) {
		return Math.round(sorted[mid]);
	}
	return Math.round((sorted[mid - 1] + sorted[mid]) / 2);
}

/**
 * Builds per-`(jobKey, name)` and per-`jobKey` median duration lookup maps from
 * historical completed jobs.
 */
export function buildJobMedianLookup(samples: readonly JobDurationSample[]): {
	byName: Map<string, number>;
	byKey: Map<string, number>;
} {
	const nameGroups = new Map<string, DurationSample[]>();
	const keyGroups = new Map<string, DurationSample[]>();
	for (const s of samples) {
		if (!Number.isFinite(s.durationMs) || s.durationMs <= 0) continue;
		const nk = `${s.jobKey}\0${s.name}`;
		let ng = nameGroups.get(nk);
		if (!ng) {
			ng = [];
			nameGroups.set(nk, ng);
		}
		ng.push(s);

		let kg = keyGroups.get(s.jobKey);
		if (!kg) {
			kg = [];
			keyGroups.set(s.jobKey, kg);
		}
		kg.push(s);
	}
	const byName = new Map<string, number>();
	for (const [k, list] of nameGroups) {
		byName.set(k, medianDurationMs(list));
	}
	const byKey = new Map<string, number>();
	for (const [k, list] of keyGroups) {
		byKey.set(k, medianDurationMs(list));
	}
	return { byName, byKey };
}

/**
 * Estimates per-job durations, DAG-aware remaining wall clock (respecting both
 * `needs:` critical path and `maxConcurrency`), and expected finish timestamp.
 */
export function estimateRunTiming(opts: {
	runStatus: string;
	runStartedAt: number;
	nowMs: number;
	jobs: readonly TimingJobInput[];
	jobSamples: readonly JobDurationSample[];
	workflowMedianMs: number;
	maxConcurrency: number;
}): RunTimingEstimate {
	const { byName, byKey } = buildJobMedianLookup(opts.jobSamples);
	const jobEstimatedMs = new Map<string, number>();
	for (const j of opts.jobs) {
		const est = byName.get(`${j.jobKey}\0${j.name}`) ?? byKey.get(j.jobKey) ?? 0;
		if (est > 0) {
			jobEstimatedMs.set(j.id, est);
		}
	}

	if (opts.runStatus !== "running" && opts.runStatus !== "queued") {
		return {
			jobEstimatedMs,
			estimatedTotalMs: opts.workflowMedianMs,
			estimatedRemainingMs: 0,
			estimatedEndAt: 0,
		};
	}

	const runElapsedMs = opts.runStartedAt > 0 ? Math.max(0, opts.nowMs - opts.runStartedAt) : 0;
	const sorted = [...opts.jobs].sort((a, b) => a.layer - b.layer);
	const finishByKey = new Map<string, number>();
	let dagRemainingMs = 0;
	let totalRemainingWorkMs = 0;
	let knownPending = 0;
	let unknownPending = 0;

	for (const j of sorted) {
		const est = jobEstimatedMs.get(j.id) ?? 0;
		let finishOffset = 0;
		if (j.status === "completed") {
			finishOffset = 0;
		} else if (j.status === "running") {
			const elapsed = j.startedAt > 0 ? Math.max(0, opts.nowMs - j.startedAt) : 0;
			if (est > 0) {
				knownPending++;
				const rem = Math.max(0, est - elapsed);
				finishOffset = rem;
				totalRemainingWorkMs += rem;
			} else {
				unknownPending++;
			}
		} else {
			// queued
			let depFinish = 0;
			for (const dep of j.needs) {
				depFinish = Math.max(depFinish, finishByKey.get(dep) ?? 0);
			}
			if (est > 0) {
				knownPending++;
				finishOffset = depFinish + est;
				totalRemainingWorkMs += est;
			} else {
				unknownPending++;
				finishOffset = depFinish;
			}
		}
		finishByKey.set(j.jobKey, Math.max(finishByKey.get(j.jobKey) ?? 0, finishOffset));
		if (finishOffset > dagRemainingMs) {
			dagRemainingMs = finishOffset;
		}
	}

	const concurrency = Math.max(1, opts.maxConcurrency);
	const concurrencyBoundMs = Math.ceil(totalRemainingWorkMs / concurrency);
	let estimatedRemainingMs = 0;
	let estimatedTotalMs = 0;

	if (knownPending > 0) {
		estimatedRemainingMs = Math.max(dagRemainingMs, concurrencyBoundMs);
		if (unknownPending > 0 && opts.workflowMedianMs > 0) {
			estimatedRemainingMs = Math.max(
				estimatedRemainingMs,
				Math.max(0, opts.workflowMedianMs - runElapsedMs),
			);
		}
		estimatedTotalMs = runElapsedMs + estimatedRemainingMs;
		// If every active job has already exceeded its historical median (remaining == 0),
		// keep estimatedTotalMs anchored to the historical baseline so the UI can show "+over".
		if (estimatedRemainingMs === 0 && opts.workflowMedianMs > 0) {
			estimatedTotalMs = opts.workflowMedianMs;
		}
	} else if (opts.workflowMedianMs > 0) {
		estimatedTotalMs = opts.workflowMedianMs;
		estimatedRemainingMs = Math.max(0, opts.workflowMedianMs - runElapsedMs);
	}

	return {
		jobEstimatedMs,
		estimatedTotalMs,
		estimatedRemainingMs,
		estimatedEndAt: estimatedRemainingMs > 0 ? opts.nowMs + estimatedRemainingMs : 0,
	};
}
