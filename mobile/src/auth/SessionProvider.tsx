import { createContext, useCallback, useContext, useEffect, useMemo, useRef, useState, type ReactNode } from "react";
import Constants from "expo-constants";
import * as SecureStore from "expo-secure-store";
import { fetch as expoFetch } from "expo/fetch";
import { useQueryClient } from "@tanstack/react-query";
import {
  createHotbedEnvironment,
  HotbedProvider,
  logoutSessionToken,
  refreshSessionToken,
  sessionNeedsRefresh,
  type HotbedEnvironment,
  type HotbedStorage,
} from "@hotbed/core/api";
import { PROJECT_STORAGE_KEY } from "@hotbed/core/lib/project";

const KEY_URL = "hotbed_controller_url";
const KEY_TOKEN = "hotbed_auth_token";
const KEY_REFRESH_AT = "hotbed_auth_refresh_at";
const KEY_PROJECT = "hotbed_selected_project";

export const DEFAULT_CONTROLLER_URL =
  (Constants.expoConfig?.extra?.defaultControllerUrl as string | undefined) ?? "https://hotbed.semistrict.com";

interface MobileSessionContextValue {
  hydrated: boolean;
  isSignedIn: boolean;
  controllerUrl: string;
  token: string | null;
  signIn: (controllerUrl: string, token: string, refreshAt?: number | null) => Promise<void>;
  signOut: () => Promise<void>;
}

const MobileSessionContext = createContext<MobileSessionContextValue>({
  hydrated: false,
  isSignedIn: false,
  controllerUrl: DEFAULT_CONTROLLER_URL,
  token: null,
  signIn: async () => {},
  signOut: async () => {},
});

/** Sync-cached storage backed by expo-secure-store so @hotbed/core's ProjectProvider works seamlessly. */
function createSecureCacheStorage(initial: Record<string, string | null>): HotbedStorage {
  const cache = new Map<string, string>();
  for (const [k, v] of Object.entries(initial)) {
    if (v !== null) cache.set(k, v);
  }
  const mapKey = (key: string) => (key === PROJECT_STORAGE_KEY ? KEY_PROJECT : key.replace(/[^a-zA-Z0-9._-]/g, "_"));
  return {
    getItem: (key) => cache.get(key) ?? null,
    setItem: (key, value) => {
      cache.set(key, value);
      void SecureStore.setItemAsync(mapKey(key), value).catch(() => {});
    },
    removeItem: (key) => {
      cache.delete(key);
      void SecureStore.deleteItemAsync(mapKey(key)).catch(() => {});
    },
  };
}

export function MobileSessionProvider({ children }: { children: ReactNode }) {
  const qc = useQueryClient();
  const [hydrated, setHydrated] = useState(false);
  const [controllerUrl, setControllerUrl] = useState(DEFAULT_CONTROLLER_URL);
  const [token, setToken] = useState<string | null>(null);
  const [storage, setStorage] = useState<HotbedStorage>(() => createSecureCacheStorage({}));

  const tokenRef = useRef<string | null>(null);
  const refreshAtRef = useRef<number | null>(null);
  const urlRef = useRef<string>(DEFAULT_CONTROLLER_URL);
  const inflightRefreshRef = useRef<Promise<string | null> | null>(null);

  tokenRef.current = token;
  urlRef.current = controllerUrl;

  const persistSession = useCallback(async (nextToken: string, nextRefreshAt: number | null) => {
    tokenRef.current = nextToken;
    refreshAtRef.current = nextRefreshAt;
    setToken(nextToken);
    await SecureStore.setItemAsync(KEY_TOKEN, nextToken);
    if (nextRefreshAt && Number.isFinite(nextRefreshAt)) {
      await SecureStore.setItemAsync(KEY_REFRESH_AT, String(nextRefreshAt));
    } else {
      await SecureStore.deleteItemAsync(KEY_REFRESH_AT).catch(() => {});
    }
  }, []);

  useEffect(() => {
    let active = true;
    void Promise.all([
      SecureStore.getItemAsync(KEY_URL).catch(() => null),
      SecureStore.getItemAsync(KEY_TOKEN).catch(() => null),
      SecureStore.getItemAsync(KEY_REFRESH_AT).catch(() => null),
      SecureStore.getItemAsync(KEY_PROJECT).catch(() => null),
    ]).then(([savedUrl, savedToken, savedRefreshAt, savedProject]) => {
      if (!active) return;
      if (savedUrl?.trim()) {
        const clean = savedUrl.trim().replace(/\/+$/, "");
        urlRef.current = clean;
        setControllerUrl(clean);
      }
      if (savedToken?.trim()) {
        tokenRef.current = savedToken.trim();
        setToken(savedToken.trim());
      }
      if (savedRefreshAt) {
        const parsed = Number(savedRefreshAt);
        refreshAtRef.current = Number.isFinite(parsed) && parsed > 0 ? parsed : null;
      }
      setStorage(createSecureCacheStorage({ [PROJECT_STORAGE_KEY]: savedProject }));
      setHydrated(true);
    });
    return () => {
      active = false;
    };
  }, []);

  const signIn = useCallback(
    async (rawUrl: string, rawToken: string, refreshAt: number | null = null) => {
      const cleanUrl = rawUrl.trim().replace(/\/+$/, "") || DEFAULT_CONTROLLER_URL;
      const cleanToken = rawToken.trim();
      urlRef.current = cleanUrl;
      setControllerUrl(cleanUrl);
      await SecureStore.setItemAsync(KEY_URL, cleanUrl);
      await persistSession(cleanToken, refreshAt);
      await qc.resetQueries();
    },
    [persistSession, qc],
  );

  const clearLocalSession = useCallback(async () => {
    tokenRef.current = null;
    refreshAtRef.current = null;
    setToken(null);
    await Promise.all([
      SecureStore.deleteItemAsync(KEY_TOKEN).catch(() => {}),
      SecureStore.deleteItemAsync(KEY_REFRESH_AT).catch(() => {}),
    ]);
    qc.clear();
  }, [qc]);

  const signOut = useCallback(async () => {
    const curToken = tokenRef.current;
    if (curToken?.startsWith("bws1.")) {
      await logoutSessionToken(urlRef.current, curToken, expoFetch as unknown as typeof globalThis.fetch);
    }
    await clearLocalSession();
  }, [clearLocalSession]);

  /**
   * Single-flight refresh for Bouncer token-mode sessions (`bws1....`).
   * All concurrent queries share one POST /auth/refresh call so Bouncer's
   * single-use session token is never raced by parallel polls.
   */
  const refreshBouncerToken = useCallback(
    async (failedToken?: string | null): Promise<string | null> => {
      const current = tokenRef.current;
      if (!current?.startsWith("bws1.")) return null;

      // Another in-flight request already rotated the token past failedToken.
      if (failedToken && current !== failedToken) {
        return current;
      }

      if (!inflightRefreshRef.current) {
        const toRefresh = current;
        inflightRefreshRef.current = (async () => {
          try {
            const renewed = await refreshSessionToken(
              urlRef.current,
              toRefresh,
              expoFetch as unknown as typeof globalThis.fetch,
            );
            await persistSession(renewed.sessionToken, renewed.refreshAt);
            return renewed.sessionToken;
          } catch (err) {
            // Only clear the session if this token is still the active one and refresh was rejected.
            const msg = err instanceof Error ? err.message : String(err);
            const isAuthRejection = /401|403|ended|invalid|expired|revoked|not authorized|sign-in/i.test(msg);
            if (isAuthRejection && tokenRef.current === toRefresh) {
              await clearLocalSession();
            }
            return null;
          } finally {
            inflightRefreshRef.current = null;
          }
        })();
      }

      return inflightRefreshRef.current;
    },
    [clearLocalSession, persistSession],
  );

  const getValidToken = useCallback(async (): Promise<string | null> => {
    const current = tokenRef.current;
    if (!current) return null;
    if (sessionNeedsRefresh(current, refreshAtRef.current)) {
      const renewed = await refreshBouncerToken(current);
      if (renewed) return renewed;
    }
    return tokenRef.current;
  }, [refreshBouncerToken]);

  const env: HotbedEnvironment = useMemo(
    () =>
      createHotbedEnvironment({
        baseUrl: controllerUrl,
        getToken: getValidToken,
        onAuthError: (failedToken) => refreshBouncerToken(failedToken),
        onSessionRotated: async ({ sessionToken, refreshAt }) => {
          await persistSession(sessionToken, refreshAt);
        },
        fetch: expoFetch as unknown as typeof globalThis.fetch,
        // JSON wire format avoids binary framing quirks across RN engines while keeping full Connect parity.
        useBinaryFormat: false,
        storage,
        signOut,
      }),
    [controllerUrl, getValidToken, refreshBouncerToken, persistSession, storage, signOut],
  );

  const value = useMemo<MobileSessionContextValue>(
    () => ({
      hydrated,
      isSignedIn: Boolean(token),
      controllerUrl,
      token,
      signIn,
      signOut,
    }),
    [hydrated, token, controllerUrl, signIn, signOut],
  );

  return (
    <MobileSessionContext.Provider value={value}>
      <HotbedProvider env={env}>{children}</HotbedProvider>
    </MobileSessionContext.Provider>
  );
}

export function useMobileSession() {
  return useContext(MobileSessionContext);
}
