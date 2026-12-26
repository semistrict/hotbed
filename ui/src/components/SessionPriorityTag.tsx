import type { Session } from "../api";
import { priorityLabel } from "../lib/sessions";

/** Where a session's work stands while the nodes are full, unless it is where every session starts; its card says how the user approved it. */
export function SessionPriorityTag({ session }: { session: Session }) {
  if (session.priority === 0 || session.endedAt !== undefined) return null;
  return (
    <span
      className={`rounded border px-1.5 py-0.5 ${session.priority > 0 ? "border-primary/50 text-primary" : "border-border text-muted-foreground"}`}
      title={session.priorityApproval ? `approved: ${session.priorityApproval}` : undefined}
    >
      {priorityLabel(session.priority)} priority
    </span>
  );
}
