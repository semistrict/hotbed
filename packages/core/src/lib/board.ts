// Shared Board & Tasks domain logic used by both web and mobile.

import { BoardTaskState, type BoardMessage, type BoardThreadSummary } from "../api";

export const EMOJI_GLYPHS: Record<string, string> = {
  thumbs_up: "👍",
  thumbs_down: "👎",
  eyes: "👀",
  tada: "🎉",
  rocket: "🚀",
  heart: "❤️",
  fire: "🔥",
  check_mark: "✅",
  white_check_mark: "✅",
  thinking: "🤔",
  wave: "👋",
  sparkles: "✨",
};

export const QUICK_REACTIONS = ["thumbs_up", "eyes", "tada", "rocket"] as const;

export function emojiDisplay(canonical: string): string {
  return EMOJI_GLYPHS[canonical] ?? `:${canonical}:`;
}

export type TaskStateTone = "primary" | "info" | "warning" | "muted" | "good" | "critical" | "faint";

export function taskStateInfo(state: BoardTaskState): { label: string; tone: TaskStateTone } {
  switch (state) {
    case BoardTaskState.READY:
      return { label: "ready", tone: "primary" };
    case BoardTaskState.CLAIMED:
      return { label: "claimed", tone: "info" };
    case BoardTaskState.BLOCKED:
      return { label: "blocked", tone: "warning" };
    case BoardTaskState.WAITING:
      return { label: "waiting", tone: "muted" };
    case BoardTaskState.COMPLETED:
      return { label: "completed", tone: "good" };
    case BoardTaskState.FAILED:
      return { label: "failed", tone: "critical" };
    case BoardTaskState.CANCELED:
      return { label: "canceled", tone: "faint" };
    default:
      return { label: "unknown", tone: "muted" };
  }
}

/** The label that names the pull request or commit that fixes a task (`hotbed board task fixed-by`). */
export const FIXED_BY_LABEL = "fixed-by";

export interface TaskFix {
  /** What the fix means for the task: to be closed once it has merged, or, on a finished task, what fixed it. */
  readonly label: "close once merged" | "fixed by";
  /** The fix, a GitHub URL shortened: owner/repo#12, owner/repo@1a2b3c4. */
  readonly name: string;
  /** Where it links to, when it is a web address. */
  readonly href?: string;
}

/** The fix a task is marked with, or null. */
export function taskFix(msg: BoardMessage): TaskFix | null {
  const fix = msg.labels[FIXED_BY_LABEL];
  if (!fix || !msg.task) return null;
  const open = [BoardTaskState.WAITING, BoardTaskState.READY, BoardTaskState.CLAIMED, BoardTaskState.BLOCKED].includes(msg.task.state);
  const github = /^https:\/\/github\.com\/([^/]+\/[^/]+)\/(pull|commit)\/(\w+)/.exec(fix);
  return {
    label: open ? "close once merged" : "fixed by",
    name: github ? `${github[1]}${github[2] === "pull" ? `#${github[3]}` : `@${github[3]!.slice(0, 7)}`}` : fix,
    href: /^https?:\/\//.test(fix) ? fix : undefined,
  };
}

export function parseLabelInput(raw: string): Record<string, string> {
  const out: Record<string, string> = {};
  for (const part of raw.split(/[\s,]+/)) {
    const trimmed = part.trim();
    if (!trimmed) continue;
    const eq = trimmed.indexOf("=");
    if (eq > 0) {
      out[trimmed.slice(0, eq).trim()] = trimmed.slice(eq + 1).trim();
    }
  }
  return out;
}

export function parseLabelFilters(raw: string | undefined): { key: string; values?: string[] }[] {
  if (!raw?.trim()) return [];
  const out: { key: string; values?: string[] }[] = [];
  for (const part of raw.split(/\s+/)) {
    const trimmed = part.trim();
    if (!trimmed) continue;
    const eq = trimmed.indexOf("=");
    if (eq > 0) {
      out.push({
        key: trimmed.slice(0, eq),
        values: trimmed
          .slice(eq + 1)
          .split(",")
          .filter(Boolean),
      });
    } else {
      out.push({ key: trimmed });
    }
  }
  return out;
}

export function parseTaskNeeds(raw: string): bigint[] {
  return raw
    .split(/[\s,]+/)
    .map((s) => s.replace(/^#/, "").trim())
    .filter((s) => /^\d+$/.test(s))
    .map((s) => BigInt(s));
}

export type TasksTab = "open" | "ready" | "claimed" | "blocked" | "waiting" | "completed" | "failed" | "canceled" | "all";

export interface TasksTabDef {
  readonly tab: TasksTab;
  readonly label: string;
  readonly states?: BoardTaskState[];
  readonly includeAll?: boolean;
}

/** The task lists, what needs a person first. */
export const TASKS_TABS: readonly TasksTabDef[] = [
  { tab: "blocked", label: "Blocked", states: [BoardTaskState.BLOCKED] },
  { tab: "open", label: "Open" },
  { tab: "ready", label: "Ready", states: [BoardTaskState.READY] },
  { tab: "claimed", label: "Claimed", states: [BoardTaskState.CLAIMED] },
  { tab: "waiting", label: "Waiting", states: [BoardTaskState.WAITING] },
  { tab: "completed", label: "Completed", states: [BoardTaskState.COMPLETED] },
  { tab: "failed", label: "Failed", states: [BoardTaskState.FAILED] },
  { tab: "canceled", label: "Canceled", states: [BoardTaskState.CANCELED] },
  { tab: "all", label: "All", includeAll: true },
];

/** The list Tasks opens on: the first tab, whose count is the badge beside Tasks in the navigation. */
export const DEFAULT_TASKS_TAB: TasksTab = TASKS_TABS[0]!.tab;

export function isTasksTab(v: unknown): v is TasksTab {
  return TASKS_TABS.some((t) => t.tab === v);
}

export function taskSearchText(summary: BoardThreadSummary): string[] {
  const m = summary.message;
  if (!m) return [];
  return [
    `#${String(m.id)}`,
    m.text,
    m.project,
    ...Object.entries(m.labels).map(([k, v]) => `${k}=${v}`),
    m.task?.forActor ?? "",
    m.task?.claim?.actor ?? "",
    m.task?.claim?.sessionId ?? "",
  ];
}

/** Platform-agnostic row search matching whitespace-separated case-insensitive tokens. */
export function filterSearchRows<T>(rows: readonly T[], query: string, fields: (row: T) => readonly (string | undefined | null)[]): T[] {
  const terms = query
    .trim()
    .toLowerCase()
    .split(/\s+/)
    .filter(Boolean);
  if (terms.length === 0) return [...rows];
  return rows.filter((row) => {
    const hay = fields(row)
      .filter((v): v is string => Boolean(v))
      .join("\n")
      .toLowerCase();
    return terms.every((term) => hay.includes(term));
  });
}

export interface FacetItem {
  value: string;
  label: string;
  count: number;
}

export function facetCounts<T>(rows: readonly T[], pick: (row: T) => string | undefined | null): FacetItem[] {
  const counts = new Map<string, number>();
  for (const r of rows) {
    const v = (pick(r) ?? "").trim();
    if (!v) continue;
    counts.set(v, (counts.get(v) ?? 0) + 1);
  }
  return [...counts.entries()]
    .map(([value, count]) => ({ value, label: value, count }))
    .sort((a, b) => b.count - a.count || a.value.localeCompare(b.value));
}
