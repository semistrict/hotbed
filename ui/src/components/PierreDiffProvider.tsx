import { WorkerPoolContextProvider } from "@pierre/diffs/react";
import { useEffect, useMemo, useState, type ReactNode } from "react";

export type CockpitThemeType = "dark" | "light" | "system";

function readThemeType(): CockpitThemeType {
  if (typeof document === "undefined") return "system";
  const attr = document.documentElement.getAttribute("data-theme");
  if (attr === "dark" || attr === "light") return attr;
  return "system";
}

/**
 * Tracks the Cockpit's light/dark theme attribute on <html> so @pierre/diffs
 * switches themes immediately alongside the rest of the UI.
 */
export function useCockpitThemeType(): CockpitThemeType {
  const [themeType, setThemeType] = useState<CockpitThemeType>(readThemeType);

  useEffect(() => {
    if (typeof document === "undefined" || typeof MutationObserver === "undefined") return;
    const sync = () => setThemeType(readThemeType());
    sync();
    const obs = new MutationObserver(sync);
    obs.observe(document.documentElement, { attributes: true, attributeFilter: ["data-theme"] });
    return () => obs.disconnect();
  }, []);

  return themeType;
}

export const PIERRE_THEME = {
  dark: "pierre-dark",
  light: "pierre-light",
} as const;

/**
 * Provides a shared @pierre/diffs background Web Worker pool for syntax
 * highlighting and inline word diffs across all diff cards on the review page.
 * Safely passes through children in non-browser/test environments without Worker.
 */
export function PierreDiffProvider({ children }: { children: ReactNode }) {
  const supportsWorkers = typeof window !== "undefined" && typeof Worker !== "undefined";

  const poolOptions = useMemo(
    () => ({
      workerFactory: () =>
        new Worker(new URL("@pierre/diffs/worker/worker.js", import.meta.url), {
          type: "module",
        }),
      poolSize: 2,
    }),
    [],
  );

  const highlighterOptions = useMemo(
    () => ({
      theme: PIERRE_THEME,
      lineDiffType: "word-alt" as const,
    }),
    [],
  );

  if (!supportsWorkers) {
    return <>{children}</>;
  }

  return (
    <WorkerPoolContextProvider poolOptions={poolOptions} highlighterOptions={highlighterOptions}>
      {children}
    </WorkerPoolContextProvider>
  );
}
