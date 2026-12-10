// Hotbed's "greenhouse at night" design tokens shared across web and mobile.
// Mirrors ui/src/styles.css semantic color roles.

export type ThemeMode = "system" | "light" | "dark";

export interface HotbedPalette {
  readonly scheme: "light" | "dark";
  readonly background: string;
  readonly foreground: string;
  readonly card: string;
  readonly cardForeground: string;
  readonly popover: string;
  readonly primary: string;
  readonly primaryForeground: string;
  readonly secondary: string;
  readonly secondaryForeground: string;
  readonly muted: string;
  readonly mutedForeground: string;
  readonly accent: string;
  readonly destructive: string;
  readonly destructiveForeground: string;
  readonly faint: string;
  readonly border: string;
  readonly borderStrong: string;
  readonly emberWash: string;
  readonly frost: string;
  readonly frostWash: string;
  readonly sprout: string;
  readonly good: string;
  readonly goodInk: string;
  readonly warning: string;
  readonly warningInk: string;
  readonly serious: string;
  readonly seriousInk: string;
  readonly critical: string;
  readonly series: readonly [string, string, string, string, string, string, string, string];
}

export const LIGHT_PALETTE: HotbedPalette = {
  scheme: "light",
  background: "#f4efe7",
  foreground: "#1c1713",
  card: "#fffdf9",
  cardForeground: "#1c1713",
  popover: "#fffdf9",
  primary: "#e2541b",
  primaryForeground: "#fff8f2",
  secondary: "#ede6dc",
  secondaryForeground: "#1c1713",
  muted: "#ede6dc",
  mutedForeground: "#6a6158",
  accent: "#e7dfd3",
  destructive: "#d03b3b",
  destructiveForeground: "#fff8f2",
  faint: "#9a9086",
  border: "rgba(28, 23, 19, 0.10)",
  borderStrong: "rgba(28, 23, 19, 0.20)",
  emberWash: "rgba(226, 84, 27, 0.10)",
  frost: "#2f84b8",
  frostWash: "rgba(47, 132, 184, 0.12)",
  sprout: "#3f8f2f",
  good: "#0ca30c",
  goodInk: "#006300",
  warning: "#fab219",
  warningInk: "#9a6200",
  serious: "#ec835a",
  seriousInk: "#b8471c",
  critical: "#d03b3b",
  series: ["#2a78d6", "#eb6834", "#1baf7a", "#eda100", "#e87ba4", "#008300", "#6250d6", "#e34948"],
};

export const DARK_PALETTE: HotbedPalette = {
  scheme: "dark",
  background: "#0e0b09",
  foreground: "#f3ece4",
  card: "#18140f",
  cardForeground: "#f3ece4",
  popover: "#1c1712",
  primary: "#ff6b2c",
  primaryForeground: "#1a0b03",
  secondary: "#221c16",
  secondaryForeground: "#f3ece4",
  muted: "#221c16",
  mutedForeground: "#a99f93",
  accent: "#2b231c",
  destructive: "#e55353",
  destructiveForeground: "#fff8f2",
  faint: "#6f665c",
  border: "rgba(255, 236, 214, 0.08)",
  borderStrong: "rgba(255, 236, 214, 0.16)",
  emberWash: "rgba(255, 107, 44, 0.12)",
  frost: "#7cc4ec",
  frostWash: "rgba(124, 196, 236, 0.12)",
  sprout: "#8fd877",
  good: "#0ca30c",
  goodInk: "#0ca30c",
  warning: "#fab219",
  warningInk: "#fbbf24",
  serious: "#ec835a",
  seriousInk: "#f49772",
  critical: "#e55353",
  series: ["#3987e5", "#d95926", "#199e70", "#c98500", "#d55181", "#0ca30c", "#9085e9", "#e66767"],
};

export function resolvePalette(mode: ThemeMode, systemScheme: "light" | "dark" | null | undefined): HotbedPalette {
  const effective = mode === "system" ? (systemScheme ?? "dark") : mode;
  return effective === "light" ? LIGHT_PALETTE : DARK_PALETTE;
}
