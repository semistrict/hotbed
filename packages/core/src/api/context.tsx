import { createContext, useContext, type ReactNode } from "react";
import { commandStreams, createClients, createHotbedTransport, type Clients, type CommandStreams } from "./connect";
import { createHotbedHttp, type HotbedHttpClient } from "./http";

/** Sync or async key-value store for user preferences (selected project, etc.). */
export interface HotbedStorage {
  getItem(key: string): string | null;
  setItem(key: string, value: string): void;
  removeItem(key: string): void;
}

export interface HotbedEnvironment {
  readonly baseUrl: string;
  readonly clients: Clients;
  readonly streams: CommandStreams;
  readonly http: HotbedHttpClient;
  readonly storage: HotbedStorage;
  /** Platform-specific sign-out handler. */
  readonly signOut: () => void | Promise<void>;
  /** Called when a token-mode route (e.g. /auth/switch-org) issues a replacement Bouncer session token. */
  readonly onSessionRotated?: (next: { sessionToken: string; refreshAt: number | null }) => void | Promise<void>;
}

const memoryStorageMap = new Map<string, string>();
export const memoryStorage: HotbedStorage = {
  getItem: (key) => memoryStorageMap.get(key) ?? null,
  setItem: (key, value) => {
    memoryStorageMap.set(key, value);
  },
  removeItem: (key) => {
    memoryStorageMap.delete(key);
  },
};

interface BrowserGlobals {
  localStorage?: HotbedStorage;
  window?: { location?: { origin?: string } };
  document?: {
    createElement(tag: string): { method: string; action: string; submit(): void };
    body?: { appendChild(el: unknown): void };
  };
}

function browserGlobals(): BrowserGlobals {
  return globalThis as unknown as BrowserGlobals;
}

export function createWebStorage(): HotbedStorage {
  return {
    getItem(key) {
      try {
        return browserGlobals().localStorage?.getItem(key) ?? null;
      } catch {
        return null;
      }
    },
    setItem(key, value) {
      try {
        browserGlobals().localStorage?.setItem(key, value);
      } catch {
        // Private windows refuse storage; choice holds for this visit.
      }
    },
    removeItem(key) {
      try {
        browserGlobals().localStorage?.removeItem(key);
      } catch {
        // Ignore storage errors.
      }
    },
  };
}

export interface CreateHotbedEnvironmentOptions {
  baseUrl: string;
  /** Optional relative HTTP base ("" on same-origin web so relative "/auth/me" works). */
  httpBaseUrl?: string;
  getToken?: () => string | null | undefined | Promise<string | null | undefined>;
  onAuthError?: (failedToken: string | null) => Promise<string | null>;
  onSessionRotated?: (next: { sessionToken: string; refreshAt: number | null }) => void | Promise<void>;
  fetch?: typeof globalThis.fetch;
  useBinaryFormat?: boolean;
  storage?: HotbedStorage;
  signOut?: () => void | Promise<void>;
}

export function createHotbedEnvironment(opts: CreateHotbedEnvironmentOptions): HotbedEnvironment {
  const transport = createHotbedTransport({
    baseUrl: opts.baseUrl,
    getToken: opts.getToken,
    onAuthError: opts.onAuthError,
    fetch: opts.fetch,
    useBinaryFormat: opts.useBinaryFormat,
  });
  const clients = createClients(transport);
  const streams = commandStreams(clients);
  const http = createHotbedHttp({
    baseUrl: opts.httpBaseUrl ?? opts.baseUrl,
    getToken: opts.getToken,
    onAuthError: opts.onAuthError,
    fetch: opts.fetch,
  });
  return {
    baseUrl: opts.baseUrl.replace(/\/+$/, ""),
    clients,
    streams,
    http,
    storage: opts.storage ?? memoryStorage,
    signOut: opts.signOut ?? (() => {}),
    onSessionRotated: opts.onSessionRotated,
  };
}

function defaultWebSignOut(): void {
  const doc = browserGlobals().document;
  if (!doc?.body) return;
  const form = doc.createElement("form");
  form.method = "POST";
  form.action = "/auth/logout";
  doc.body.appendChild(form);
  form.submit();
}

export const defaultWebEnvironment: HotbedEnvironment = createHotbedEnvironment({
  baseUrl: browserGlobals().window?.location?.origin ?? "http://127.0.0.1:7120",
  httpBaseUrl: "",
  storage: createWebStorage(),
  signOut: defaultWebSignOut,
});

const HotbedContext = createContext<HotbedEnvironment>(defaultWebEnvironment);

export function HotbedProvider({ env, children }: { env: HotbedEnvironment; children: ReactNode }) {
  return <HotbedContext.Provider value={env}>{children}</HotbedContext.Provider>;
}

export function useHotbedEnv(): HotbedEnvironment {
  return useContext(HotbedContext);
}

export function useHotbedClients(): Clients {
  return useContext(HotbedContext).clients;
}

export function useHotbedStreams(): CommandStreams {
  return useContext(HotbedContext).streams;
}

export function useHotbedHttp(): HotbedHttpClient {
  return useContext(HotbedContext).http;
}
