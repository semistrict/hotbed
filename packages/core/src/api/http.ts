export interface HotbedHttpClient {
  readonly baseUrl: string;
  fetchJson<T>(path: string, init?: RequestInit): Promise<T>;
  fetchRaw(path: string, init?: RequestInit): Promise<Response>;
}

export interface CreateHttpOptions {
  /** Base origin (e.g. "" on same-origin web, or "https://hotbed.semistrict.com" on mobile). */
  baseUrl?: string;
  /** Optional Bearer token provider. When absent/empty, falls back to same-origin cookies on web. */
  getToken?: () => string | null | undefined;
  /** Optional custom fetch implementation. */
  fetch?: typeof globalThis.fetch;
}

/** Resolves a controller path ("/auth/me") against a base URL. */
export function resolveControllerUrl(baseUrl: string, path: string): string {
  if (/^https?:\/\//i.test(path)) return path;
  const trimmedBase = baseUrl.replace(/\/+$/, "");
  if (!trimmedBase) return path;
  return `${trimmedBase}${path.startsWith("/") ? path : `/${path}`}`;
}

/**
 * Creates a platform-agnostic JSON HTTP client for the controller's non-Connect
 * routes (/auth/*, /admin/*, /api/*, /healthz).
 */
export function createHotbedHttp(opts: CreateHttpOptions = {}): HotbedHttpClient {
  const baseUrl = (opts.baseUrl ?? "").replace(/\/+$/, "");

  async function fetchRaw(path: string, init?: RequestInit): Promise<Response> {
    const fetchImpl = opts.fetch ?? globalThis.fetch;
    const headers = new Headers(init?.headers);
    if (!headers.has("Accept")) headers.set("Accept", "application/json");
    if (init?.body && !headers.has("Content-Type")) headers.set("Content-Type", "application/json");
    const token = opts.getToken?.()?.trim();
    if (token && !headers.has("Authorization")) {
      headers.set("Authorization", `Bearer ${token}`);
    }
    const url = resolveControllerUrl(baseUrl, path);
    return fetchImpl(url, {
      ...init,
      headers,
      ...(token ? {} : { credentials: "same-origin" as const }),
    });
  }

  async function fetchJson<T>(path: string, init?: RequestInit): Promise<T> {
    const res = await fetchRaw(path, init);
    const data = (await res.json().catch(() => ({}))) as Record<string, unknown>;
    if (!res.ok) {
      const msg =
        typeof data.error_description === "string"
          ? data.error_description
          : typeof data.error === "string"
            ? data.error
            : typeof data.message === "string"
              ? data.message
              : `HTTP ${res.status}`;
      throw new Error(msg);
    }
    return data as T;
  }

  return { baseUrl, fetchJson, fetchRaw };
}
