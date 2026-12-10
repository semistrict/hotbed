import { createContext, useCallback, useContext, useEffect, useMemo, useRef, useState, type ReactNode } from "react";
import Constants from "expo-constants";
import * as SecureStore from "expo-secure-store";
import { fetch as expoFetch } from "expo/fetch";
import { useQueryClient } from "@tanstack/react-query";
import {
  createHotbedEnvironment,
  HotbedProvider,
  logoutSessionToken,
  type HotbedEnvironment,
  type HotbedStorage,
} from "@hotbed/core/api";
import { PROJECT_STORAGE_KEY } from "@hotbed/core/lib/project";

const KEY_URL = "hotbed_controller_url";
const KEY_TOKEN = "hotbed_auth_token";
const KEY_PROJECT = "hotbed_selected_project";

export const DEFAULT_CONTROLLER_URL =
  (Constants.expoConfig?.extra?.defaultControllerUrl as string | undefined) ?? "https://hotbed.semistrict.com";

interface MobileSessionContextValue {
  hydrated: boolean;
  isSignedIn: boolean;
  controllerUrl: string;
  token: string | null;
  signIn: (controllerUrl: string, token: string) => Promise<void>;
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
  tokenRef.current = token;

  useEffect(() => {
    let active = true;
    void Promise.all([
      SecureStore.getItemAsync(KEY_URL).catch(() => null),
      SecureStore.getItemAsync(KEY_TOKEN).catch(() => null),
      SecureStore.getItemAsync(KEY_PROJECT).catch(() => null),
    ]).then(([savedUrl, savedToken, savedProject]) => {
      if (!active) return;
      if (savedUrl?.trim()) setControllerUrl(savedUrl.trim().replace(/\/+$/, ""));
      if (savedToken?.trim()) {
        tokenRef.current = savedToken.trim();
        setToken(savedToken.trim());
      }
      setStorage(createSecureCacheStorage({ [PROJECT_STORAGE_KEY]: savedProject }));
      setHydrated(true);
    });
    return () => {
      active = false;
    };
  }, []);

  const signIn = useCallback(
    async (rawUrl: string, rawToken: string) => {
      const cleanUrl = rawUrl.trim().replace(/\/+$/, "") || DEFAULT_CONTROLLER_URL;
      const cleanToken = rawToken.trim();
      tokenRef.current = cleanToken;
      setControllerUrl(cleanUrl);
      setToken(cleanToken);
      await Promise.all([
        SecureStore.setItemAsync(KEY_URL, cleanUrl),
        SecureStore.setItemAsync(KEY_TOKEN, cleanToken),
      ]);
      await qc.resetQueries();
    },
    [qc],
  );

  const signOut = useCallback(async () => {
    const curToken = tokenRef.current;
    if (curToken?.startsWith("bws1.")) {
      await logoutSessionToken(controllerUrl, curToken, expoFetch as unknown as typeof globalThis.fetch);
    }
    tokenRef.current = null;
    setToken(null);
    await SecureStore.deleteItemAsync(KEY_TOKEN).catch(() => {});
    qc.clear();
  }, [controllerUrl, qc]);

  const env: HotbedEnvironment = useMemo(
    () =>
      createHotbedEnvironment({
        baseUrl: controllerUrl,
        getToken: () => tokenRef.current,
        fetch: expoFetch as unknown as typeof globalThis.fetch,
        // JSON wire format avoids binary framing quirks across RN engines while keeping full Connect parity.
        useBinaryFormat: false,
        storage,
        signOut,
      }),
    [controllerUrl, storage, signOut],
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
