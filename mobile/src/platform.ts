import { Alert, Platform } from "react-native";
import * as Haptics from "expo-haptics";
import * as SecureStore from "expo-secure-store";
import { fetch as expoFetch } from "expo/fetch";

interface WebGlobals {
  localStorage?: {
    getItem(key: string): string | null;
    setItem(key: string, value: string): void;
    removeItem(key: string): void;
  };
  location?: { origin?: string; assign?: (url: string) => void };
  document?: {
    documentElement?: { style?: { backgroundColor?: string; colorScheme?: string } };
    body?: { style?: { backgroundColor?: string; color?: string } };
  };
  confirm?: (message?: string) => boolean;
}

function webGlobals(): WebGlobals {
  return globalThis as unknown as WebGlobals;
}

export const isWeb = Platform.OS === "web";

/** Cross-platform fetch: native uses expo/fetch (streaming support), web uses standard fetch. */
export const platformFetch: typeof globalThis.fetch = isWeb
  ? (...args) => globalThis.fetch(...args)
  : (expoFetch as unknown as typeof globalThis.fetch);

/** Cross-platform key-value store: expo-secure-store on iOS/Android, localStorage on web. */
export async function kvGet(key: string): Promise<string | null> {
  if (isWeb) {
    try {
      return webGlobals().localStorage?.getItem(key) ?? null;
    } catch {
      return null;
    }
  }
  return SecureStore.getItemAsync(key).catch(() => null);
}

export async function kvSet(key: string, value: string): Promise<void> {
  if (isWeb) {
    try {
      webGlobals().localStorage?.setItem(key, value);
    } catch {
      // Ignore private-mode / quota errors.
    }
    return;
  }
  await SecureStore.setItemAsync(key, value);
}

export async function kvDelete(key: string): Promise<void> {
  if (isWeb) {
    try {
      webGlobals().localStorage?.removeItem(key);
    } catch {
      // Ignore storage errors.
    }
    return;
  }
  await SecureStore.deleteItemAsync(key).catch(() => {});
}

/** Confirmation dialog that works on native (Alert.alert) and web (window.confirm). */
export function confirmAction(
  title: string,
  message: string,
  confirmLabel: string,
  onConfirm: () => void,
  destructive = true,
): void {
  if (isWeb) {
    const confirmFn = webGlobals().confirm;
    if (!confirmFn || confirmFn(`${title}\n\n${message}`)) {
      onConfirm();
    }
    return;
  }
  Alert.alert(title, message, [
    { text: "Cancel", style: "cancel" },
    { text: confirmLabel, style: destructive ? "destructive" : "default", onPress: onConfirm },
  ]);
}

export function hapticSelection(): void {
  if (isWeb) return;
  void Haptics.selectionAsync().catch(() => {});
}

export function hapticImpact(): void {
  if (isWeb) return;
  void Haptics.impactAsync(Haptics.ImpactFeedbackStyle.Light).catch(() => {});
}

/** Returns the browser origin when running on HTTP(S) web, or null on native. */
export function getWebOrigin(): string | null {
  if (!isWeb) return null;
  const origin = webGlobals().location?.origin;
  if (origin && /^https?:\/\//i.test(origin)) {
    return origin.replace(/\/+$/, "");
  }
  return null;
}

/** Navigates the current browser tab on web. No-op on native. */
export function navigateWeb(url: string): void {
  if (!isWeb) return;
  webGlobals().location?.assign?.(url);
}

/** Appends `?ui=desktop` (or `&ui=desktop`) so desktop cockpit routes open without mobile auto-redirect. */
export function withDesktopUiParam(url: string): string {
  try {
    const parsed = new URL(url);
    parsed.searchParams.set("ui", "desktop");
    return parsed.toString();
  } catch {
    return url.includes("?") ? `${url}&ui=desktop` : `${url}?ui=desktop`;
  }
}

/** Syncs the HTML page background and color-scheme on web to match the active Hotbed palette. */
export function syncWebDocumentTheme(background: string, foreground: string, scheme: "dark" | "light"): void {
  if (!isWeb) return;
  const doc = webGlobals().document;
  if (doc?.documentElement?.style) {
    doc.documentElement.style.backgroundColor = background;
    doc.documentElement.style.colorScheme = scheme;
  }
  if (doc?.body?.style) {
    doc.body.style.backgroundColor = background;
    doc.body.style.color = foreground;
  }
}
