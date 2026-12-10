import type { ReactNode } from "react";
import {
  ActivityIndicator,
  Platform,
  Pressable,
  ScrollView,
  StyleSheet,
  Text,
  TextInput,
  View,
  type StyleProp,
  type TextInputProps,
  type ViewStyle,
} from "react-native";
import * as Haptics from "expo-haptics";
import { useTheme } from "../theme/ThemeProvider";

export const MONO_FONT = Platform.select({ ios: "Menlo", android: "monospace", default: "monospace" });

export type Tone = "default" | "primary" | "ember" | "frost" | "good" | "warning" | "critical" | "muted";

export function useToneColors(tone: Tone) {
  const { palette } = useTheme();
  switch (tone) {
    case "primary":
    case "ember":
      return { fg: palette.primary, bg: palette.emberWash, border: palette.primary };
    case "frost":
      return { fg: palette.frost, bg: palette.frostWash, border: palette.frost };
    case "good":
      return { fg: palette.goodInk, bg: "rgba(12, 163, 12, 0.12)", border: palette.good };
    case "warning":
      return { fg: palette.warningInk, bg: "rgba(250, 178, 25, 0.14)", border: palette.warning };
    case "critical":
      return { fg: palette.critical, bg: "rgba(229, 83, 83, 0.14)", border: palette.critical };
    case "muted":
      return { fg: palette.mutedForeground, bg: palette.muted, border: palette.border };
    default:
      return { fg: palette.foreground, bg: palette.secondary, border: palette.border };
  }
}

export function Card({
  children,
  style,
  onPress,
}: {
  children: ReactNode;
  style?: StyleProp<ViewStyle>;
  onPress?: () => void;
}) {
  const { palette } = useTheme();
  const cardStyle = [
    styles.card,
    { backgroundColor: palette.card, borderColor: palette.border },
    style,
  ];
  if (onPress) {
    return (
      <Pressable
        onPress={() => {
          void Haptics.selectionAsync().catch(() => {});
          onPress();
        }}
        style={({ pressed }) => [cardStyle, pressed && { opacity: 0.85, borderColor: palette.borderStrong }]}
      >
        {children}
      </Pressable>
    );
  }
  return <View style={cardStyle}>{children}</View>;
}

export function SectionHeader({
  title,
  subtitle,
  right,
}: {
  title: string;
  subtitle?: string;
  right?: ReactNode;
}) {
  const { palette } = useTheme();
  return (
    <View style={styles.sectionHeader}>
      <View style={{ flex: 1 }}>
        <Text style={[styles.eyebrow, { color: palette.mutedForeground }]}>{title}</Text>
        {subtitle ? (
          <Text style={[styles.sectionSub, { color: palette.faint }]} numberOfLines={2}>
            {subtitle}
          </Text>
        ) : null}
      </View>
      {right}
    </View>
  );
}

export function StatTile({
  label,
  value,
  unit,
  foot,
  tone = "default",
}: {
  label: string;
  value: string | number;
  unit?: string;
  foot?: string;
  tone?: Tone;
}) {
  const { palette } = useTheme();
  const t = useToneColors(tone);
  return (
    <View style={[styles.statTile, { backgroundColor: palette.card, borderColor: palette.border }]}>
      <Text style={[styles.eyebrow, { color: palette.mutedForeground }]} numberOfLines={1}>
        {label}
      </Text>
      <View style={styles.statValueRow}>
        <Text style={[styles.statValue, { color: tone === "default" ? palette.foreground : t.fg }]} numberOfLines={1}>
          {String(value)}
        </Text>
        {unit ? <Text style={[styles.statUnit, { color: palette.mutedForeground }]}>{unit}</Text> : null}
      </View>
      {foot ? (
        <Text style={[styles.statFoot, { color: palette.faint }]} numberOfLines={1}>
          {foot}
        </Text>
      ) : null}
    </View>
  );
}

export function Badge({ label, tone = "muted" }: { label: string; tone?: Tone }) {
  const t = useToneColors(tone);
  return (
    <View style={[styles.badge, { backgroundColor: t.bg, borderColor: t.border }]}>
      <Text style={[styles.badgeText, { color: t.fg }]} numberOfLines={1}>
        {label}
      </Text>
    </View>
  );
}

export function Chip({
  label,
  active,
  count,
  onPress,
}: {
  label: string;
  active: boolean;
  count?: number;
  onPress: () => void;
}) {
  const { palette } = useTheme();
  return (
    <Pressable
      onPress={() => {
        void Haptics.selectionAsync().catch(() => {});
        onPress();
      }}
      style={[
        styles.chip,
        {
          backgroundColor: active ? palette.emberWash : palette.card,
          borderColor: active ? palette.primary : palette.border,
        },
      ]}
    >
      <Text style={[styles.chipText, { color: active ? palette.foreground : palette.mutedForeground }]}>
        {label}
      </Text>
      {count !== undefined && count > 0 ? (
        <Text style={[styles.chipCount, { color: active ? palette.primary : palette.faint }]}>{count}</Text>
      ) : null}
    </Pressable>
  );
}

export function SegmentedControl<T extends string>({
  items,
  value,
  onChange,
}: {
  items: readonly { value: T; label: string; badge?: number }[];
  value: T;
  onChange: (next: T) => void;
}) {
  const { palette } = useTheme();
  return (
    <View style={[styles.segmented, { backgroundColor: palette.secondary, borderColor: palette.border }]}>
      {items.map((item) => {
        const active = item.value === value;
        return (
          <Pressable
            key={item.value}
            onPress={() => {
              void Haptics.selectionAsync().catch(() => {});
              onChange(item.value);
            }}
            style={[
              styles.segmentedItem,
              active && { backgroundColor: palette.card, borderColor: palette.borderStrong },
            ]}
          >
            <Text
              style={[
                styles.segmentedLabel,
                { color: active ? palette.foreground : palette.mutedForeground },
                active && { fontWeight: "600" },
              ]}
              numberOfLines={1}
            >
              {item.label}
            </Text>
            {item.badge !== undefined && item.badge > 0 ? (
              <Text style={[styles.segmentedBadge, { color: active ? palette.primary : palette.faint }]}>
                {item.badge}
              </Text>
            ) : null}
          </Pressable>
        );
      })}
    </View>
  );
}

export function Button({
  label,
  onPress,
  variant = "primary",
  disabled,
  loading,
  style,
}: {
  label: string;
  onPress: () => void;
  variant?: "primary" | "secondary" | "destructive" | "ghost";
  disabled?: boolean;
  loading?: boolean;
  style?: StyleProp<ViewStyle>;
}) {
  const { palette } = useTheme();
  const bg =
    variant === "primary"
      ? palette.primary
      : variant === "destructive"
        ? palette.destructive
        : variant === "secondary"
          ? palette.secondary
          : "transparent";
  const fg =
    variant === "primary"
      ? palette.primaryForeground
      : variant === "destructive"
        ? palette.destructiveForeground
        : palette.foreground;
  const borderColor = variant === "ghost" ? palette.border : "transparent";

  return (
    <Pressable
      disabled={disabled || loading}
      onPress={() => {
        void Haptics.impactAsync(Haptics.ImpactFeedbackStyle.Light).catch(() => {});
        onPress();
      }}
      style={({ pressed }) => [
        styles.button,
        { backgroundColor: bg, borderColor },
        (disabled || loading) && { opacity: 0.45 },
        pressed && { opacity: 0.8 },
        style,
      ]}
    >
      {loading ? (
        <ActivityIndicator size="small" color={fg} />
      ) : (
        <Text style={[styles.buttonText, { color: fg }]}>{label}</Text>
      )}
    </Pressable>
  );
}

export function TextInputField({
  label,
  style,
  ...rest
}: TextInputProps & { label?: string }) {
  const { palette } = useTheme();
  return (
    <View style={{ gap: 6 }}>
      {label ? <Text style={[styles.eyebrow, { color: palette.mutedForeground }]}>{label}</Text> : null}
      <TextInput
        placeholderTextColor={palette.faint}
        {...rest}
        style={[
          styles.input,
          {
            backgroundColor: palette.background,
            borderColor: palette.borderStrong,
            color: palette.foreground,
          },
          rest.multiline && styles.textarea,
          style,
        ]}
      />
    </View>
  );
}

export function ProgressBar({ value, color }: { value: number; color?: string }) {
  const { palette } = useTheme();
  const pct = Math.max(0, Math.min(1, Number.isFinite(value) ? value : 0));
  const fill = color ?? (pct >= 0.9 ? palette.critical : pct >= 0.75 ? palette.warning : palette.primary);
  return (
    <View style={[styles.progressTrack, { backgroundColor: palette.muted }]}>
      <View style={[styles.progressFill, { width: `${Math.round(pct * 100)}%`, backgroundColor: fill }]} />
    </View>
  );
}

export function KeyValueRow({ label, value, mono }: { label: string; value: string; mono?: boolean }) {
  const { palette } = useTheme();
  return (
    <View style={styles.kvRow}>
      <Text style={[styles.kvLabel, { color: palette.mutedForeground }]}>{label}</Text>
      <Text
        style={[styles.kvValue, { color: palette.foreground }, mono && { fontFamily: MONO_FONT, fontSize: 12 }]}
        selectable
      >
        {value}
      </Text>
    </View>
  );
}

export function EmptyState({ message }: { message: string }) {
  const { palette } = useTheme();
  return (
    <Card style={{ alignItems: "center", paddingVertical: 28 }}>
      <Text style={[styles.emptyText, { color: palette.mutedForeground }]}>{message}</Text>
    </Card>
  );
}

export function ErrorBanner({ error }: { error: unknown }) {
  const { palette } = useTheme();
  if (!error) return null;
  const msg = error instanceof Error ? error.message : String(error);
  return (
    <View style={[styles.errorBanner, { backgroundColor: palette.card, borderColor: palette.critical }]}>
      <Text style={[styles.errorText, { color: palette.critical }]}>{msg}</Text>
    </View>
  );
}

export function LoadingView({ label = "Loading…" }: { label?: string }) {
  const { palette } = useTheme();
  return (
    <View style={styles.loadingWrap}>
      <ActivityIndicator color={palette.primary} />
      <Text style={[styles.loadingText, { color: palette.mutedForeground }]}>{label}</Text>
    </View>
  );
}

export function ChipRow({ children }: { children: ReactNode }) {
  return (
    <ScrollView
      horizontal
      showsHorizontalScrollIndicator={false}
      contentContainerStyle={styles.chipRow}
    >
      {children}
    </ScrollView>
  );
}

const styles = StyleSheet.create({
  card: {
    borderRadius: 14,
    borderWidth: 1,
    padding: 14,
    gap: 8,
  },
  sectionHeader: {
    flexDirection: "row",
    alignItems: "center",
    justifyContent: "space-between",
    gap: 8,
    marginTop: 6,
  },
  sectionSub: {
    fontSize: 12,
    marginTop: 2,
  },
  eyebrow: {
    fontFamily: MONO_FONT,
    fontSize: 10.5,
    letterSpacing: 1.1,
    textTransform: "uppercase",
  },
  statTile: {
    flex: 1,
    minWidth: 135,
    borderRadius: 12,
    borderWidth: 1,
    padding: 12,
    gap: 4,
  },
  statValueRow: {
    flexDirection: "row",
    alignItems: "baseline",
    gap: 4,
  },
  statValue: {
    fontSize: 24,
    fontWeight: "700",
    fontVariant: ["tabular-nums"],
  },
  statUnit: {
    fontFamily: MONO_FONT,
    fontSize: 11,
  },
  statFoot: {
    fontSize: 11,
  },
  badge: {
    paddingHorizontal: 7,
    paddingVertical: 2,
    borderRadius: 6,
    borderWidth: 1,
    alignSelf: "flex-start",
  },
  badgeText: {
    fontFamily: MONO_FONT,
    fontSize: 10.5,
    fontWeight: "600",
  },
  chipRow: {
    flexDirection: "row",
    gap: 8,
    paddingVertical: 2,
  },
  chip: {
    flexDirection: "row",
    alignItems: "center",
    gap: 5,
    paddingHorizontal: 11,
    paddingVertical: 6,
    borderRadius: 999,
    borderWidth: 1,
  },
  chipText: {
    fontFamily: MONO_FONT,
    fontSize: 11.5,
  },
  chipCount: {
    fontFamily: MONO_FONT,
    fontSize: 11,
    fontWeight: "700",
  },
  segmented: {
    flexDirection: "row",
    borderRadius: 10,
    borderWidth: 1,
    padding: 3,
    gap: 3,
  },
  segmentedItem: {
    flex: 1,
    flexDirection: "row",
    alignItems: "center",
    justifyContent: "center",
    gap: 4,
    paddingVertical: 7,
    paddingHorizontal: 6,
    borderRadius: 7,
    borderWidth: 1,
    borderColor: "transparent",
  },
  segmentedLabel: {
    fontSize: 12.5,
  },
  segmentedBadge: {
    fontFamily: MONO_FONT,
    fontSize: 10.5,
    fontWeight: "700",
  },
  button: {
    paddingHorizontal: 14,
    paddingVertical: 10,
    borderRadius: 10,
    borderWidth: 1,
    alignItems: "center",
    justifyContent: "center",
    minHeight: 40,
  },
  buttonText: {
    fontSize: 13.5,
    fontWeight: "600",
  },
  input: {
    borderWidth: 1,
    borderRadius: 10,
    paddingHorizontal: 12,
    paddingVertical: 10,
    fontSize: 14,
  },
  textarea: {
    minHeight: 84,
    textAlignVertical: "top",
  },
  progressTrack: {
    height: 6,
    borderRadius: 999,
    overflow: "hidden",
  },
  progressFill: {
    height: "100%",
    borderRadius: 999,
  },
  kvRow: {
    flexDirection: "row",
    justifyContent: "space-between",
    alignItems: "flex-start",
    gap: 12,
  },
  kvLabel: {
    fontFamily: MONO_FONT,
    fontSize: 11,
    textTransform: "uppercase",
    letterSpacing: 0.7,
  },
  kvValue: {
    flex: 1,
    textAlign: "right",
    fontSize: 13,
  },
  emptyText: {
    fontSize: 13.5,
    textAlign: "center",
    lineHeight: 20,
  },
  errorBanner: {
    borderWidth: 1,
    borderRadius: 10,
    padding: 12,
  },
  errorText: {
    fontFamily: MONO_FONT,
    fontSize: 12,
  },
  loadingWrap: {
    flex: 1,
    alignItems: "center",
    justifyContent: "center",
    paddingVertical: 48,
    gap: 10,
  },
  loadingText: {
    fontFamily: MONO_FONT,
    fontSize: 12,
  },
});
