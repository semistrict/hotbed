import { useRef } from "react";

// A transport failure can hide a committed response. Retry the same draft
// with the same ID until the server replies or the author changes it.
export function useReviewSubmission() {
  const pending = useRef<{ draft: string; id: string } | null>(null);
  return async <T extends object, R>(draft: T, send: (input: T & { submissionId: string }) => Promise<R>) => {
    const body = JSON.stringify(draft);
    if (pending.current?.draft !== body) pending.current = { draft: body, id: crypto.randomUUID() };
    const attempt = pending.current;
    const result = await send({ ...draft, submissionId: attempt.id });
    if (pending.current === attempt) pending.current = null;
    return result;
  };
}
