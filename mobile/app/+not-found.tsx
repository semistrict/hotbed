import { useEffect } from "react";
import { Redirect, usePathname, type Href } from "expo-router";
import { parseHotbedUrl, routeToExpoPath } from "@hotbed/core/routing";
import { useMobileSession } from "../src/auth/SessionProvider";
import { LoadingView } from "../src/components/ui";
import { isWeb, navigateWeb, withDesktopUiParam } from "../src/platform";

/**
 * Web & native catch-all route: translates desktop cockpit deep links
 * (`/tasks`, `/cluster`, `/commands`, `/sessions`, `/reviews`, `/ci`, `/nodes`,
 * `/mobile`) into their Expo Router screens, and hands desktop-only pages
 * (`/admin-explorer`, `/settings`, `/org`, `/logs`, `/memories`) cleanly to the
 * desktop cockpit (`?ui=desktop`) on web.
 */
export default function NotFoundScreen() {
  const pathname = usePathname() || "/";
  const { controllerUrl } = useMobileSession();

  const normalized = pathname.replace(/\/+$/, "") || "/";
  if (normalized === "/" || normalized === "/mobile") {
    return <Redirect href="/(tabs)/questions" />;
  }

  const parsed = parseHotbedUrl(pathname);
  const mapped = parsed ? routeToExpoPath(parsed) : null;

  const isOpenWebFallback = !mapped || mapped.startsWith("/open-web");

  useEffect(() => {
    if (isWeb && isOpenWebFallback) {
      navigateWeb(withDesktopUiParam(`${controllerUrl}${pathname}`));
    }
  }, [controllerUrl, isOpenWebFallback, pathname]);

  if (!isOpenWebFallback && mapped) {
    return <Redirect href={mapped as Href} />;
  }

  if (isWeb) {
    return <LoadingView label="Opening desktop cockpit…" />;
  }

  return <Redirect href={(mapped ?? "/(tabs)/questions") as Href} />;
}
