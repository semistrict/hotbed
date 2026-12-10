import { parseHotbedUrl, routeToExpoPath } from "@hotbed/core/routing";

/**
 * Expo Router native-intent hook for iOS Universal Links
 * (`https://hotbed.semistrict.com/...`) and custom-scheme links (`hotbed://...`).
 * Translates any cockpit URL into its matching native screen or `/open-web`.
 */
export function redirectSystemPath({ path }: { path: string; initial: boolean }): string {
  const parsed = parseHotbedUrl(path);
  if (!parsed) return "/(tabs)/questions";
  return routeToExpoPath(parsed);
}
