// Bouncer Device Login client for native/mobile apps, speaking the exact same
// /auth/device/start + /auth/device/poll protocol as the Go CLI (internal/cliauth).

import { resolveControllerUrl } from "./http";

export interface DeviceLoginStart {
  userCode: string;
  verificationUri: string;
  verificationUriComplete: string;
  expiresIn: number;
  interval: number;
  deviceToken: string;
}

export interface RefreshedSession {
  sessionToken: string;
  /** Unix timestamp (seconds) after which the controller requires a refresh. */
  refreshAt: number | null;
  user?: { id: string; login: string; name: string };
  organization?: { id: string; name: string; role: string } | null;
}

export type DevicePollResult =
  | { status: "pending"; interval?: number }
  | ({ status: "approved" } & RefreshedSession)
  | { status: "failed"; error: string };

export interface ControllerHealth {
  ok?: boolean;
  version?: string;
  build?: number;
  commit?: string;
}

async function postAuthJson<T>(
  baseUrl: string,
  path: string,
  body?: unknown,
  token?: string,
  fetchImpl: typeof globalThis.fetch = globalThis.fetch,
): Promise<T> {
  const headers: Record<string, string> = { Accept: "application/json" };
  if (body !== undefined) headers["Content-Type"] = "application/json";
  if (token) headers.Authorization = `Bearer ${token}`;
  const res = await fetchImpl(resolveControllerUrl(baseUrl, path), {
    method: "POST",
    headers,
    body: body !== undefined ? JSON.stringify(body) : undefined,
  });
  const data = (await res.json().catch(() => ({}))) as Record<string, unknown>;
  if (!res.ok) {
    const msg =
      typeof data.error_description === "string"
        ? data.error_description
        : typeof data.message === "string"
          ? data.message
          : typeof data.error === "string"
            ? data.error
            : `HTTP ${res.status}`;
    throw new Error(msg);
  }
  return data as T;
}

export async function startDeviceLogin(
  baseUrl: string,
  fetchImpl: typeof globalThis.fetch = globalThis.fetch,
): Promise<DeviceLoginStart> {
  const raw = await postAuthJson<Record<string, unknown>>(baseUrl, "/auth/device/start", undefined, undefined, fetchImpl);
  const verificationUri = String(raw.verification_uri ?? "").trim();
  const verificationUriComplete = String(raw.verification_uri_complete ?? "").trim() || verificationUri;
  const deviceToken = String(raw.device_token ?? "").trim();
  if (!deviceToken || !verificationUriComplete) {
    throw new Error("Controller did not return a valid device login challenge");
  }
  return {
    userCode: String(raw.user_code ?? "").trim(),
    verificationUri,
    verificationUriComplete,
    expiresIn: typeof raw.expires_in === "number" && raw.expires_in > 0 ? raw.expires_in : 300,
    interval: typeof raw.interval === "number" && raw.interval > 0 ? raw.interval : 2,
    deviceToken,
  };
}

function parseSessionPayload(raw: Record<string, unknown>): RefreshedSession | null {
  const sessionToken = String(raw.session_token ?? raw.token ?? raw.session ?? "").trim();
  if (!sessionToken) return null;
  const rawRefresh = raw.refresh_at;
  const refreshAt =
    typeof rawRefresh === "number" && Number.isFinite(rawRefresh) && rawRefresh > 0 ? rawRefresh : null;
  const rawUser = raw.user as Record<string, unknown> | undefined;
  const rawOrg = raw.organization as Record<string, unknown> | null | undefined;
  return {
    sessionToken,
    refreshAt,
    user: rawUser
      ? {
          id: String(rawUser.sub ?? rawUser.id ?? ""),
          login: String(rawUser.username ?? rawUser.login ?? rawUser.sub ?? ""),
          name: String(rawUser.name ?? rawUser.username ?? ""),
        }
      : undefined,
    organization: rawOrg
      ? {
          id: String(rawOrg.id ?? ""),
          name: String(rawOrg.name ?? ""),
          role: String(rawOrg.role ?? "member"),
        }
      : null,
  };
}

export async function pollDeviceLogin(
  baseUrl: string,
  deviceToken: string,
  fetchImpl: typeof globalThis.fetch = globalThis.fetch,
): Promise<DevicePollResult> {
  const raw = await postAuthJson<Record<string, unknown>>(
    baseUrl,
    "/auth/device/poll",
    { device_token: deviceToken, mode: "token" },
    undefined,
    fetchImpl,
  );
  const status = String(raw.status ?? "");
  if (status === "pending") {
    return {
      status: "pending",
      interval: typeof raw.interval === "number" && raw.interval > 0 ? raw.interval : undefined,
    };
  }
  if (status === "approved") {
    const parsed = parseSessionPayload(raw);
    if (!parsed) {
      return { status: "failed", error: "Approved response did not contain a session token" };
    }
    return {
      status: "approved",
      ...parsed,
    };
  }
  return {
    status: "failed",
    error: String(raw.error_description ?? raw.error ?? (status || "Device authorization failed")),
  };
}

/** Renews a Bouncer token-mode session (`bws1....`) via POST /auth/refresh. */
export async function refreshSessionToken(
  baseUrl: string,
  currentToken: string,
  fetchImpl: typeof globalThis.fetch = globalThis.fetch,
): Promise<RefreshedSession> {
  const raw = await postAuthJson<Record<string, unknown>>(baseUrl, "/auth/refresh", undefined, currentToken, fetchImpl);
  const parsed = parseSessionPayload(raw);
  if (!parsed) {
    throw new Error("Controller did not return a refreshed session token");
  }
  return parsed;
}

/** Whether a Bouncer token-mode session should be renewed proactively (60s margin, matching internal/cliauth). */
export function sessionNeedsRefresh(token: string | null | undefined, refreshAtSec: number | null | undefined, nowMs = Date.now()): boolean {
  if (!token?.startsWith("bws1.")) return false;
  if (!refreshAtSec || !Number.isFinite(refreshAtSec)) return false;
  return nowMs / 1000 + 60 >= refreshAtSec;
}

export async function logoutSessionToken(
  baseUrl: string,
  token: string,
  fetchImpl: typeof globalThis.fetch = globalThis.fetch,
): Promise<void> {
  await postAuthJson(baseUrl, "/auth/logout", undefined, token, fetchImpl).catch(() => undefined);
}

export async function fetchControllerHealth(
  baseUrl: string,
  fetchImpl: typeof globalThis.fetch = globalThis.fetch,
): Promise<ControllerHealth> {
  const res = await fetchImpl(resolveControllerUrl(baseUrl, "/healthz"), {
    headers: { Accept: "application/json" },
  });
  if (!res.ok) throw new Error(`GET /healthz: HTTP ${res.status}`);
  return (await res.json()) as ControllerHealth;
}
