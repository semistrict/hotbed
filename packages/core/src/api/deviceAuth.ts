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

export type DevicePollResult =
  | { status: "pending"; interval?: number }
  | {
      status: "approved";
      sessionToken: string;
      user?: { id: string; login: string; name: string };
      organization?: { id: string; name: string; role: string } | null;
    }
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
    const sessionToken = String(raw.session_token ?? raw.token ?? raw.session ?? "").trim();
    if (!sessionToken) {
      return { status: "failed", error: "Approved response did not contain a session token" };
    }
    const rawUser = raw.user as Record<string, unknown> | undefined;
    const rawOrg = raw.organization as Record<string, unknown> | null | undefined;
    return {
      status: "approved",
      sessionToken,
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
  return {
    status: "failed",
    error: String(raw.error_description ?? raw.error ?? (status || "Device authorization failed")),
  };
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
