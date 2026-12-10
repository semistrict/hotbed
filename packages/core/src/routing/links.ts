// Universal Link & cockpit URL parser shared between web and mobile.
// Parses both HTTPS links (https://hotbed.semistrict.com/questions/715) and
// custom-scheme links (hotbed://questions/715) into typed native/web routes.

import type { CommandStateSlug, QuestionOrderSlug } from "../api/types";
import type { QuestionTab } from "../lib/questions";
import type { ReviewsTab } from "../lib/reviews";
import type { SessionStatus } from "../lib/sessions";
import type { TasksTab } from "../lib/board";

export type HotbedRoute =
  | { kind: "home" }
  | { kind: "questions"; tab?: QuestionTab; sort?: QuestionOrderSlug }
  | { kind: "question"; id: number }
  | { kind: "board"; q?: string; label?: string; by?: string }
  | { kind: "boardThread"; id: string }
  | { kind: "tasks"; tab?: TasksTab; q?: string }
  | { kind: "commands"; state?: CommandStateSlug | "live"; node?: string; repo?: string; outcome?: "failed" | "succeeded" }
  | { kind: "command"; id: string }
  | { kind: "sessions"; q?: string; status?: SessionStatus; agent?: string; model?: string }
  | { kind: "session"; id: string }
  | { kind: "reviews"; tab?: ReviewsTab; q?: string; model?: string }
  | { kind: "review"; id: number }
  | { kind: "ci" }
  | { kind: "ciRun"; id: string; job?: string }
  | { kind: "cluster" }
  | { kind: "nodes" }
  | { kind: "node"; hostname: string }
  | { kind: "webOnly"; path: string; url: string };

const QUESTION_TABS = new Set<string>(["inbox", "outbox", "handled", "deleted", "all"]);
const QUESTION_SORTS = new Set<string>(["rank", "newest", "oldest", "updated"]);
const TASK_TABS = new Set<string>(["open", "ready", "claimed", "blocked", "waiting", "completed", "failed", "canceled", "all"]);
const REVIEW_TABS = new Set<string>(["open", "closed", "all"]);
const SESSION_STATUSES = new Set<string>(["working", "idle", "abandoned", "scheduled", "ended"]);
const COMMAND_STATES = new Set<string>(["live", "queued", "running", "parked", "paused", "succeeded", "failed", "cancelled"]);

function textParam(params: URLSearchParams, key: string): string | undefined {
  const v = params.get(key)?.trim();
  return v ? v : undefined;
}

function positiveInt(raw: string | undefined): number | null {
  if (!raw || !/^\d+$/.test(raw)) return null;
  const n = Number(raw);
  return Number.isSafeInteger(n) && n > 0 ? n : null;
}

/**
 * Extracts normalized pathname + search params from any Hotbed URL:
 * - https://hotbed.semistrict.com/questions/42?tab=inbox
 * - hotbed://questions/42
 * - /questions/42
 */
export function normalizeHotbedInput(raw: string, defaultOrigin = "https://hotbed.semistrict.com"): { pathname: string; searchParams: URLSearchParams; fullUrl: string } | null {
  const trimmed = raw.trim();
  if (!trimmed) return null;

  let pathname = "";
  let searchParams: URLSearchParams;
  let fullUrl: string;

  if (trimmed.startsWith("/")) {
    try {
      const u = new URL(trimmed, defaultOrigin);
      pathname = u.pathname;
      searchParams = u.searchParams;
      fullUrl = u.toString();
    } catch {
      return null;
    }
  } else if (/^hotbed:\/\//i.test(trimmed)) {
    try {
      // hotbed://questions/42 puts "questions" in host and "/42" in pathname.
      const u = new URL(trimmed);
      const combined = `/${[u.host, u.pathname.replace(/^\/+/, "")].filter(Boolean).join("/")}`;
      pathname = combined === "/" ? "/" : combined.replace(/\/+$/, "");
      searchParams = u.searchParams;
      const webUrl = new URL(pathname, defaultOrigin);
      webUrl.search = u.search;
      fullUrl = webUrl.toString();
    } catch {
      return null;
    }
  } else {
    try {
      const u = new URL(trimmed);
      if (u.protocol !== "https:" && u.protocol !== "http:") return null;
      pathname = u.pathname;
      searchParams = u.searchParams;
      fullUrl = u.toString();
    } catch {
      return null;
    }
  }

  pathname = pathname.replace(/\/+$/, "") || "/";
  return { pathname, searchParams, fullUrl };
}

/** Parses any Hotbed web URL, custom scheme URL, or relative path into a typed HotbedRoute. */
export function parseHotbedUrl(raw: string, defaultOrigin = "https://hotbed.semistrict.com"): HotbedRoute | null {
  const normalized = normalizeHotbedInput(raw, defaultOrigin);
  if (!normalized) return null;
  const { pathname, searchParams, fullUrl } = normalized;
  const parts = pathname.split("/").filter(Boolean).map((p) => {
    try {
      return decodeURIComponent(p);
    } catch {
      return p;
    }
  });

  if (parts.length === 0) return { kind: "home" };

  const [head, second] = parts;
  switch (head) {
    case "questions": {
      if (second !== undefined) {
        const id = positiveInt(second);
        if (id !== null) return { kind: "question", id };
        break;
      }
      const tab = textParam(searchParams, "tab");
      const sort = textParam(searchParams, "sort");
      return {
        kind: "questions",
        tab: tab && QUESTION_TABS.has(tab) ? (tab as QuestionTab) : undefined,
        sort: sort && QUESTION_SORTS.has(sort) ? (sort as QuestionOrderSlug) : undefined,
      };
    }
    case "board": {
      if (second !== undefined) return { kind: "boardThread", id: second };
      return {
        kind: "board",
        q: textParam(searchParams, "q"),
        label: textParam(searchParams, "label"),
        by: textParam(searchParams, "by"),
      };
    }
    case "tasks": {
      const tab = textParam(searchParams, "tab");
      return {
        kind: "tasks",
        tab: tab && TASK_TABS.has(tab) ? (tab as TasksTab) : undefined,
        q: textParam(searchParams, "q"),
      };
    }
    case "commands":
    case "history": {
      if (head === "commands" && second !== undefined) return { kind: "command", id: second };
      const state = textParam(searchParams, "state");
      const outcome = textParam(searchParams, "outcome");
      return {
        kind: "commands",
        state: state && COMMAND_STATES.has(state) ? (state as CommandStateSlug | "live") : undefined,
        node: textParam(searchParams, "node"),
        repo: textParam(searchParams, "repo"),
        outcome: outcome === "failed" || outcome === "succeeded" ? outcome : undefined,
      };
    }
    case "sessions": {
      if (second !== undefined) return { kind: "session", id: second };
      const status = textParam(searchParams, "status");
      return {
        kind: "sessions",
        q: textParam(searchParams, "q"),
        status: status && SESSION_STATUSES.has(status) ? (status as SessionStatus) : undefined,
        agent: textParam(searchParams, "agent"),
        model: textParam(searchParams, "model"),
      };
    }
    case "reviews": {
      if (second !== undefined) {
        const id = positiveInt(second);
        if (id !== null) return { kind: "review", id };
        break;
      }
      const tab = textParam(searchParams, "tab");
      return {
        kind: "reviews",
        tab: tab && REVIEW_TABS.has(tab) ? (tab as ReviewsTab) : undefined,
        q: textParam(searchParams, "q"),
        model: textParam(searchParams, "model"),
      };
    }
    case "ci": {
      if (second !== undefined) {
        return { kind: "ciRun", id: second, job: textParam(searchParams, "job") };
      }
      return { kind: "ci" };
    }
    case "cluster":
      return { kind: "cluster" };
    case "nodes":
      if (second !== undefined) return { kind: "node", hostname: second };
      return { kind: "nodes" };
  }

  return { kind: "webOnly", path: `${pathname}${searchParams.toString() ? `?${searchParams.toString()}` : ""}`, url: fullUrl };
}

/**
 * Converts a parsed HotbedRoute to an Expo Router path (used by +native-intent.tsx
 * for iOS Universal Links and custom-scheme deep links).
 */
export function routeToExpoPath(route: HotbedRoute): string {
  const qs = (entries: Record<string, string | undefined>) => {
    const p = new URLSearchParams();
    for (const [k, v] of Object.entries(entries)) {
      if (v) p.set(k, v);
    }
    const s = p.toString();
    return s ? `?${s}` : "";
  };

  switch (route.kind) {
    case "home":
      return "/(tabs)/questions";
    case "questions":
      return `/(tabs)/questions${qs({ tab: route.tab, sort: route.sort })}`;
    case "question":
      return `/questions/${route.id}`;
    case "board":
      return `/(tabs)/board${qs({ view: "threads", q: route.q, label: route.label, by: route.by })}`;
    case "boardThread":
      return `/board/${encodeURIComponent(route.id)}`;
    case "tasks":
      return `/(tabs)/board${qs({ view: "tasks", tab: route.tab, q: route.q })}`;
    case "commands":
      return `/(tabs)/runs${qs({ view: "commands", state: route.state, node: route.node, repo: route.repo, outcome: route.outcome })}`;
    case "command":
      return `/commands/${encodeURIComponent(route.id)}`;
    case "sessions":
      return `/(tabs)/runs${qs({ view: "sessions", q: route.q, status: route.status, agent: route.agent, model: route.model })}`;
    case "session":
      return `/sessions/${encodeURIComponent(route.id)}`;
    case "reviews":
      return `/(tabs)/runs${qs({ view: "reviews", tab: route.tab, q: route.q, model: route.model })}`;
    case "review":
      return `/reviews/${route.id}`;
    case "ci":
      return "/(tabs)/runs?view=ci";
    case "ciRun":
      return `/ci/${encodeURIComponent(route.id)}${qs({ job: route.job })}`;
    case "cluster":
      return "/(tabs)/fleet";
    case "nodes":
      return "/(tabs)/fleet?section=nodes";
    case "node":
      return `/nodes/${encodeURIComponent(route.hostname)}`;
    case "webOnly":
      return `/open-web${qs({ url: route.url, path: route.path })}`;
  }
}

/** Builds a canonical web URL for sharing or "Open in Browser". */
export function formatHotbedUrl(route: HotbedRoute, origin = "https://hotbed.semistrict.com"): string {
  const base = origin.replace(/\/+$/, "");
  switch (route.kind) {
    case "home":
      return `${base}/`;
    case "questions":
      return `${base}/questions`;
    case "question":
      return `${base}/questions/${route.id}`;
    case "board":
      return `${base}/board`;
    case "boardThread":
      return `${base}/board/${encodeURIComponent(route.id)}`;
    case "tasks":
      return `${base}/tasks`;
    case "commands":
      return `${base}/commands`;
    case "command":
      return `${base}/commands/${encodeURIComponent(route.id)}`;
    case "sessions":
      return `${base}/sessions`;
    case "session":
      return `${base}/sessions/${encodeURIComponent(route.id)}`;
    case "reviews":
      return `${base}/reviews`;
    case "review":
      return `${base}/reviews/${route.id}`;
    case "ci":
      return `${base}/ci`;
    case "ciRun":
      return `${base}/ci/${encodeURIComponent(route.id)}`;
    case "cluster":
      return `${base}/cluster`;
    case "nodes":
      return `${base}/nodes`;
    case "node":
      return `${base}/nodes/${encodeURIComponent(route.hostname)}`;
    case "webOnly":
      return route.url;
  }
}
