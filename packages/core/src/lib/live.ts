import { CommandState, type Command } from "../api";

/** A command that has not ended: waiting, running, or frozen (parked for memory, or paused by its soft time limit). */
export function isLive(c: { state: CommandState }): boolean {
  return (
    c.state === CommandState.QUEUED ||
    c.state === CommandState.RUNNING ||
    c.state === CommandState.PARKED ||
    c.state === CommandState.PAUSED
  );
}

/**
 * Whether a command can be sampled and inspected now: it has started, and is
 * no shell (`hotbed shell`), which its worker only stops.
 */
export function canInspect(c: Pick<Command, "state" | "ssh">): boolean {
  return isLive(c) && c.state !== CommandState.QUEUED && !c.ssh;
}
