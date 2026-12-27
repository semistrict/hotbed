import type { ServiceImpl } from "@connectrpc/connect";
import { clone, create } from "@bufbuild/protobuf";
import type { ControllerContext } from "../context.ts";
import { ErrorCode, hotbedError } from "../errors.ts";
import {
	ClaimThreadLaunchResponseSchema,
	DeleteFailureWatchResponseSchema,
	FailureWatchSchema,
	ListFailureWatchesResponseSchema,
	ReportThreadLaunchResponseSchema,
	ThreadLaunchState,
	type FailureWatch,
	type FailureWatchService,
	type JobFailure,
} from "../gen/hotbed/v1/hotbed_pb.ts";
import {
	ciRunFailure,
	FAILURE_EVENTS,
	scheduledRunFailure,
	threadMessage,
	threadTitle,
} from "../job-failures.ts";
import { repoById } from "../project-scope.ts";
import { KEEP_RUNS } from "../store/schedules.ts";

const LAUNCHES_SHOWN = 50;
const MAX_NAME = 40;
const NAME_RE = /^[a-z][a-z0-9]*(-[a-z0-9]+)*$/;

export function createFailureWatchService(
	ctrl: ControllerContext,
): ServiceImpl<typeof FailureWatchService> {
	const watches = ctrl.store.failureWatches;
	const invalid = (msg: string) => hotbedError(ErrorCode.InvalidArgs, msg);

	function withLaunches(w: FailureWatch, limit: number): FailureWatch {
		w.launches = watches.launches(w.name, limit);
		return w;
	}

	/** The repo of w's job, which must exist; sets w.project to the job's. */
	function repoOfJob(w: FailureWatch, sessionId: string): string {
		if (w.job.case === "schedule" && w.job.value) {
			const sc = ctrl.store.schedules.get(w.job.value);
			w.project = sc.project;
			return sc.repo;
		}
		if (w.job.case === "workflow" && w.job.value) {
			if (!w.project && sessionId) w.project = ctrl.store.sessions.get(sessionId).project;
			if (!w.project) {
				throw invalid(`say which project's workflow ${w.job.value} is`).withSuggestion(
					"pass -p PROJECT (hotbed ci workflows --all)",
				);
			}
			return ctrl.store.ci.getWorkflow(w.project, w.job.value).repo;
		}
		throw invalid("name the job to watch").withSuggestion(
			"pass --schedule NAME (hotbed schedule ls) or --workflow NAME (hotbed ci workflows)",
		);
	}

	function latestFailure(w: FailureWatch): JobFailure | undefined {
		if (w.job.case === "schedule") {
			for (const run of ctrl.store.schedules.runs(w.job.value, KEEP_RUNS)) {
				const f = scheduledRunFailure(run);
				if (f) return f;
			}
			return undefined;
		}
		const wf = ctrl.store.ci.getWorkflow(w.project, w.job.value ?? "");
		const run = ctrl.store.ci.latestFailedRun(wf.project, wf.workflowName);
		return run && ciRunFailure(run, ctrl.store.ci.listJobs(run.id));
	}

	return {
		putFailureWatch(req) {
			if (!req.watch) throw invalid("no failure watch");
			const w = clone(FailureWatchSchema, req.watch);
			if (!NAME_RE.test(w.name) || w.name.length > MAX_NAME) {
				throw invalid(
					`failure watch name "${w.name}" must be lowercase words joined by dashes, at most ${MAX_NAME} characters`,
				);
			}
			const repoId = repoOfJob(w, req.sessionId);
			if (w.events.length === 0) w.events = ["schedule"];
			for (const e of w.events) {
				if (!FAILURE_EVENTS.includes(e)) {
					throw invalid(`event "${e}" is none of ${FAILURE_EVENTS.join(", ")}`);
				}
			}
			if (Boolean(w.provider) !== Boolean(w.model)) {
				throw invalid("--provider and --model go together");
			}
			if (w.options.length > 0 && !w.model) throw invalid("--option needs --provider and --model");
			for (const o of w.options) {
				if (o.indexOf("=") <= 0) throw invalid(`option "${o}" is not ID=VALUE`);
			}

			w.d7LinkId = "";
			if (!w.base) w.base = `origin/${repoById(ctrl, repoId).branch || "main"}`;
			if (w.d7Thread) {
				for (const id of [w.d7Thread, w.d7Environment]) {
					if (id === "." || id === ".." || id.length > 1024 || id.trim() !== id)
						throw invalid("Invalid D7 thread or environment ID");
				}
				if (w.host || w.dir || req.dirRemote || w.provider || w.model || w.options.length)
					throw invalid("D7 inherits the machine, project and model from --d7-thread");
				if (
					!/^[A-Za-z0-9][A-Za-z0-9_./-]{0,199}$/.test(w.base) ||
					/\.\.|\/\/|(?:\.lock|\.|\/)$/.test(w.base)
				)
					throw invalid("Invalid D7 base branch");
				const link = ctrl.store.d7.link();
				if (link.status !== "active" || !link.launches)
					throw hotbedError(
						ErrorCode.NotAuthorized,
						"Enable D7 launches in Organization → D7 Cloud",
					);
				w.d7LinkId = link.id;
			} else {
				if (w.d7Environment) throw invalid("--d7-environment requires --d7-thread");
				w.host = w.host.trim();
				if (!w.host) throw invalid("name the machine whose T3 Code starts the threads (--host)");
				if (!w.dir.startsWith("/")) {
					throw invalid(
						`the T3 Code project's folder "${w.dir}" must be an absolute path`,
					).withSuggestion("pass --dir PATH, or run it in a checkout of the project");
				}
				const project = ctrl.store.projects.get(w.project);
				if (req.dirRemote && !project.repos.includes(req.dirRemote)) {
					throw invalid(
						`${w.dir} is a checkout of ${req.dirRemote}, not of a repo of project ${project.name} (${project.repos.join(", ")})`,
					).withSuggestion("pass --dir with the project's checkout");
				}
			}

			const now = BigInt(ctrl.now());
			w.createdAt = watches.tryGet(w.name)?.createdAt ?? now;
			w.updatedAt = now;
			watches.put(w);
			return withLaunches(w, 1);
		},

		listFailureWatches() {
			return create(ListFailureWatchesResponseSchema, {
				watches: watches.list().map((w) => withLaunches(w, 1)),
			});
		},

		getFailureWatch(req) {
			return withLaunches(watches.get(req.name), LAUNCHES_SHOWN);
		},

		deleteFailureWatch(req) {
			watches.get(req.name);
			watches.delete(req.name);
			return create(DeleteFailureWatchResponseSchema);
		},

		pauseFailureWatch(req) {
			const w = watches.get(req.name);
			w.paused = req.paused;
			w.updatedAt = BigInt(ctrl.now());
			watches.put(w);
			return withLaunches(w, 1);
		},

		launchFailureThread(req) {
			const w = watches.get(req.name);
			const f = latestFailure(w);
			if (!f) throw hotbedError(ErrorCode.NotFound, `the job of ${w.name} has no failed run`);
			const had = watches.launchOfRun(w.name, f.runId);
			if (had?.state === ThreadLaunchState.STARTED) {
				throw hotbedError(
					ErrorCode.Conflict,
					`its latest failed run, ${f.runId}, has its thread: ${had.threadUrl || had.threadId}`,
				);
			}
			if (had?.state === ThreadLaunchState.PENDING || had?.state === ThreadLaunchState.STARTING) {
				if (!had.host) throw hotbedError(ErrorCode.Conflict, "D7 launch already pending");
				throw hotbedError(
					ErrorCode.Conflict,
					`a thread for its latest failed run, ${f.runId}, waits for the hotbed daemon on ${had.host}`,
				).withSuggestion(`hotbed daemon status on ${had.host}`);
			}
			return watches.queue(w, f);
		},

		claimThreadLaunch(req) {
			const l = watches.claim(req.host, ctrl.now());
			if (!l) return create(ClaimThreadLaunchResponseSchema);
			const w = watches.get(l.watch);
			const earlier = watches.launches(w.name, LAUNCHES_SHOWN).filter((e) => e.id < l.id);
			return create(ClaimThreadLaunchResponseSchema, {
				launch: l,
				watch: w,
				title: threadTitle(w, l),
				message: threadMessage(w, l, earlier, ctrl.store.meta.get("public_origin") ?? ""),
			});
		},

		reportThreadLaunch(req) {
			const l = watches.getLaunch(req.id);
			if (!l.host) throw invalid("D7 launches cannot be reported by a daemon");
			if (l.state === ThreadLaunchState.STARTED) return create(ReportThreadLaunchResponseSchema);
			l.error = req.error;
			if (req.threadId) {
				l.state = ThreadLaunchState.STARTED;
				l.threadId = req.threadId;
				l.threadUrl = req.threadUrl;
			} else {
				l.state = req.retry ? ThreadLaunchState.PENDING : ThreadLaunchState.FAILED;
			}
			l.endedAt = req.retry ? undefined : BigInt(ctrl.now());
			watches.save(l);
			return create(ReportThreadLaunchResponseSchema);
		},
	};
}
