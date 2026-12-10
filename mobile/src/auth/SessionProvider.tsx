import { createContext, useCallback, useContext, useEffect, useMemo, useRef, useState, type ReactNode } from "react";
import Constants from "expo-constants";
import { useQueryClient } from "@tanstack/react-query";
import {
  createHotbedEnvironment,
  createHotbedHttp,
  HotbedProvider,
  logoutSessionToken,
  refreshSessionToken,
  sessionNeedsRefresh,
  type HotbedEnvironment,
  type HotbedStorage,
} from "@hotbed/core/api";
import { fetchAuthMeWith } from "@hotbed/core/lib/auth";
import { PROJECT_STORAGE_KEY } from "@hotbed/core/lib/project";
import { getWebOrigin, isWeb, kvDelete, kvGet, kvSet, navigateWeb, platformFetch } from "../platform";

const KEY_URL = "hotbed_controller_url";
const KEY_TOKEN = "hotbed_auth_token";
const KEY_REFRESH_AT = "hotbed_auth_refresh_at";
const KEY_PROJECT = "hotbed_selected_project";

export const DEFAULT_CONTROLLER_URL =
  getWebOrigin() ??
  (Constants.expoConfig?.extra?.defaultControllerUrl as string | undefined) ??
  "https://hotbed.semistrict.com";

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

/** Sync-cached storage backed by SecureStore (native) or localStorage (web) so @hotbed/core's ProjectProvider works seamlessly. */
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
      void kvSet(mapKey(key), value).catch(() => {});
    },
    removeItem: (key) => {
      cache.delete(key);
      void kvDelete(mapKey(key)).catch(() => {});
    },
  };
}

export function MobileSessionProvider({ children }: { children: ReactNode }) {
  const qc = useQueryClient();
  const [hydrated, setHydrated] = useState(false);
  const [controllerUrl, setControllerUrl] = useState(DEFAULT_CONTROLLER_URL);
  const [token, setToken] = useState<string | null>(null);
  const [cookieSignedIn, setCookieSignedIn] = useState(false);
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
    setCookieSignedIn(false);
    await kvSet(KEY_TOKEN, nextToken);
    if (nextRefreshAt && Number.isFinite(nextRefreshAt)) {
      await kvSet(KEY_REFRESH_AT, String(nextRefreshAt));
    } else {
      await kvDelete(KEY_REFRESH_AT);
    }
  }, []);

  useEffect(() => {
    let active = true;
    void Promise.all([kvGet(KEY_URL), kvGet(KEY_TOKEN), kvGet(KEY_REFRESH_AT), kvGet(KEY_PROJECT)]).then(
      async ([savedUrl, savedToken, savedRefreshAt, savedProject]) => {
        if (!active) return;
        let effectiveUrl = DEFAULT_CONTROLLER_URL;
        if (savedUrl?.trim()) {
          effectiveUrl = savedUrl.trim().replace(/\/+$/, "");
          urlRef.current = effectiveUrl;
          setControllerUrl(effectiveUrl);
        }
        const trimmedToken = savedToken?.trim() || null;
        if (trimmedToken) {
          tokenRef.current = trimmedToken;
          setToken(trimmedToken);
        }
        if (savedRefreshAt) {
          const parsed = Number(savedRefreshAt);
          refreshAtRef.current = Number.isFinite(parsed) && parsed > 0 ? parsed : null;
        }
        setStorage(createSecureCacheStorage({ [PROJECT_STORAGE_KEY]: savedProject }));

        // On web, if no Bearer token is stored, probe same-origin cookie/proxy auth.
        if (isWeb && !trimmedToken) {
          try {
            const http = createHotbedHttp({ baseUrl: effectiveUrl, fetch: platformFetch });
            const me = await fetchAuthMeWith(http);
            if (active && me?.authenticated) {
              setCookieSignedIn(true);
            }
          } catch {
            // Fall through to the sign-in screen.
          }
        }
        if (active) setHydrated(true);
      },
    );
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
      await kvSet(KEY_URL, cleanUrl);
      await persistSession(cleanToken, refreshAt);
      await qc.resetQueries();
    },
    [persistSession, qc],
  );

  const clearLocalSession = useCallback(async () => {
    tokenRef.current = null;
    refreshAtRef.current = null;
    setToken(null);
    setCookieSignedIn(false);
    await Promise.all([kvDelete(KEY_TOKEN), kvDelete(KEY_REFRESH_AT)]);
    qc.clear();
  }, [qc]);

  const signOut = useCallback(async () => {
    const curToken = tokenRef.current;
    const wasCookie = !curToken && cookieSignedIn;
    if (curToken?.startsWith("bws1.")) {
      await logoutSessionToken(urlRef.current, curToken, platformFetch);
    } else if (wasCookie) {
      await platformFetch(`${urlRef.current.replace(/\/+$/, "")}/auth/logout`, {
        method: "POST",
        credentials: "same-origin",
      }).catch(() => {});
    }
    await clearLocalSession();
    if (isWeb && wasCookie) {
      navigateWeb("/auth/login");
    }
  }, [clearLocalSession, cookieSignedIn]);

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
            const renewed = await refreshSessionToken(urlRef.current, toRefresh, platformFetch);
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
        fetch: platformFetch,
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
      isSignedIn: Boolean(token) || cookieSignedIn,
      controllerUrl,
      token,
      signIn,
      signOut,
    }),
    [hydrated, token, cookieSignedIn, controllerUrl, signIn, signOut],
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
