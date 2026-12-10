import { createContext, useCallback, useContext, useEffect, useMemo, useState, type ReactNode } from "react";
import { useColorScheme } from "react-native";
import { resolvePalette, type HotbedPalette, type ThemeMode } from "@hotbed/core/theme";
import { kvGet, kvSet, syncWebDocumentTheme } from "../platform";

const THEME_KEY = "hotbed_theme_mode";

interface ThemeContextValue {
  mode: ThemeMode;
  setMode: (next: ThemeMode) => void;
  palette: HotbedPalette;
  isDark: boolean;
}

const ThemeContext = createContext<ThemeContextValue>({
  mode: "system",
  setMode: () => {},
  palette: resolvePalette("dark", "dark"),
  isDark: true,
});

export function ThemeProvider({ children }: { children: ReactNode }) {
  const systemScheme = useColorScheme();
  const [mode, setModeState] = useState<ThemeMode>("system");

  useEffect(() => {
    void kvGet(THEME_KEY).then((saved) => {
      if (saved === "light" || saved === "dark" || saved === "system") {
        setModeState(saved);
      }
    });
  }, []);

  const setMode = useCallback((next: ThemeMode) => {
    setModeState(next);
    void kvSet(THEME_KEY, next).catch(() => {});
  }, []);

  const palette = useMemo(() => resolvePalette(mode, systemScheme), [mode, systemScheme]);

  useEffect(() => {
    syncWebDocumentTheme(palette.background, palette.foreground, palette.scheme);
  }, [palette.background, palette.foreground, palette.scheme]);

  const value = useMemo<ThemeContextValue>(
    () => ({ mode, setMode, palette, isDark: palette.scheme === "dark" }),
    [mode, setMode, palette],
  );

  return <ThemeContext.Provider value={value}>{children}</ThemeContext.Provider>;
}

export function useTheme() {
  return useContext(ThemeContext);
}
