---
name: hotbed-schedules
description: Run recurring hotbed commands on a cron schedule, each run a session of its own, look into their runs, and start a T3 Code thread whenever one (or a CI workflow) fails. Use when work should run by itself, such as a nightly benchmark, or a failed nightly should start a thread.
license: MIT
---

# Scheduled commands

Recurring work, such as a nightly measurement, runs by itself:

```sh
hotbed schedule add nightly -r app --cron '0 2 * * *' --arch amd64 \
  --env BENCH_ENV=nightly -- scripts/nightly.sh
hotbed schedule show nightly                # the command, the next run, its runs and their sessions
hotbed schedule run nightly                 # a run now; prints its session, for hotbed poll -s and logs
```

- **Each run is a session of its own**, `NAME-YYYYMMDD-HHMM`, with a fresh workspace of the repo
  at its branch's head, in which the command runs detached at `/work/REPO`. It takes `run`'s
  flags (`--env`, `--kind`, `--mem`, `--arch`, `--runtime`, `--vm-cpus`, `--vm-mem`). `--node HOST` is
  also accepted to pin every run to one machine, but is **discouraged** (pinned schedules cannot
  fail over when that host is offline or busy; prefer `--arch` and resource requirements unless the
  schedule specifically needs one host). Nothing persists between runs except what the command
  keeps outside the workspace (such as what it pushes to git).
- **Waiting for room.** A run that no node has room for waits 15 minutes, then ends as not started;
  give one that needs a busy node longer with `--queue-limit 6h`.
- **Its log is all there is** of a failure at night, so keep all of it: in a script, put `hotbed-keep`
  before a command whose output a filter cuts down (`hotbed-keep make 2>&1 | grep FAIL`), and read the
  rest with `hotbed output COMMAND --kept N`. `schedule add` refuses a command that is itself such a
  pipe without it (`PIPE_DROPS_OUTPUT`), but does not see into a script file.
- **Its session's end.** A run is never abandoned while its command runs. One that succeeds ends
  its session. One that fails keeps it for the idle hour, so you can `hotbed run -s SESSION -r REPO --
  ...` in its workspace to look; its log stays (`hotbed logs COMMAND`).
- **Cron** has five fields in the controller's time zone (`CRON_TZ=Europe/Lisbon 0 2 * * *` for
  another). Runs never overlap: a slot that comes while the previous run is still going is
  `skipped`. A slot that passes while the controller is down is `missed`, not run late.
  A run the controller was starting when it stopped is taken up again, in the same session, once
  it is back, if that is within its queue limit (15 minutes, or `--queue-limit`)
  and the schedule was not changed meanwhile.
- `schedule add` with an existing name replaces it. `schedule ls [-p PROJECT | --all-projects]`
  lists the active project's schedules by default. `schedule pause`, `resume`, `rm`.

## A thread for each failure

`hotbed on-failure` starts a D7 or T3 Code thread whenever a scheduled command or a registered CI workflow
fails:

```sh
hotbed on-failure add fix-nightly --schedule nightly --prompt "Fix it and open a PR."
hotbed on-failure add fix-d7 --schedule nightly --d7-thread THREAD --d7-environment ENV
hotbed on-failure add fix-ci-nightly --workflow nightly -p app --dir ~/src/app
hotbed on-failure ls                        # the watches, and each one's latest failure and thread
hotbed on-failure show fix-nightly          # every failure it recorded, and the thread each got
hotbed on-failure launch fix-nightly        # a thread now for the latest failed run: to try it, or again
```

- **T3 Code.** Threads start in the T3 Code project at `--dir` (default: this checkout) on this machine,
  each in a new worktree of `--base` (default: `origin/` and the repo's branch). `hotbed daemon` starts
  them there. A failure while the machine sleeps or T3 Code is closed waits for both. Of several that
  waited, the newest gets the thread, which is told of the others.
- **What counts.** Runs the cron schedule started; `--event workflow_dispatch|push|pull_request`
  (repeatable) names others. A run that failed or could not start counts; one cancelled, skipped or
  missed does not. A run gets one thread, however often its jobs are rerun.
- **What the thread is told.** The run, why it failed, its failed jobs, how to look into it, the threads
  of earlier failures, and to hand over to a thread already on them, then `--prompt` (or `--prompt-file`). `--provider`, `--model` and `--option
  effort=high` pick the agent.
- D7 requires explicit launch permission on the organization link. Use `--d7-thread` to inherit the authorized source thread's project and settings. Supply `--d7-environment` for ambiguous IDs. Omit host, directory and model options. A newer failure supersedes an unaccepted launch. Recreate the watch after relinking.
- `on-failure add` with an existing name replaces it. `pause`, `resume`, `rm`.
