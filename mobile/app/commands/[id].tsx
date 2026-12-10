import { useState } from "react";
import { RefreshControl, ScrollView, StyleSheet, Text, View } from "react-native";
import { Stack, useLocalSearchParams, useRouter } from "expo-router";
import * as WebBrowser from "expo-web-browser";
import {
  CommandState,
  commandStateLabel,
  duration,
  formatHotbedUrl,
  speedup,
  useCommandDetailViewModel,
} from "@hotbed/core";
import { useMobileSession } from "../../src/auth/SessionProvider";
import {
  Badge,
  Button,
  Card,
  EmptyState,
  ErrorBanner,
  KeyValueRow,
  LoadingView,
  MONO_FONT,
  SectionHeader,
  StatTile,
  TextInputField,
  type Tone,
} from "../../src/components/ui";
import { useTheme } from "../../src/theme/ThemeProvider";

function stateTone(s: CommandState): Tone {
  switch (s) {
    case CommandState.RUNNING:
      return "ember";
    case CommandState.PARKED:
    case CommandState.PAUSED:
      return "frost";
    case CommandState.SUCCEEDED:
      return "good";
    case CommandState.FAILED:
      return "critical";
    default:
      return "muted";
  }
}

export default function CommandDetailScreen() {
  const { palette } = useTheme();
  const { controllerUrl } = useMobileSession();
  const router = useRouter();
  const { id } = useLocalSearchParams<{ id: string }>();
  const [logQuery, setLogQuery] = useState("");

  const vm = useCommandDetailViewModel(id ?? "", { logQuery });
  const displayedLines = logQuery.trim()
    ? vm.matches.map((m) => ({ idx: m.line, text: vm.lines[m.line] ?? "" }))
    : vm.lines.slice(-400).map((text, idx) => ({ idx, text }));

  return (
    <>
      <Stack.Screen options={{ title: `Command ${id?.slice(0, 10) ?? ""}` }} />
      <ScrollView
        style={{ flex: 1, backgroundColor: palette.background }}
        contentContainerStyle={styles.scroll}
        refreshControl={
          <RefreshControl refreshing={vm.log.isRefetching} onRefresh={() => void vm.refetch()} tintColor={palette.primary} />
        }
      >
        {!vm.snapshot && vm.isLoading ? (
          <LoadingView label="Loading command…" />
        ) : !vm.summary ? (
          <EmptyState message={`Command ${id} was not found in the active snapshot or 24h history.`} />
        ) : (
          <>
            <Card style={{ gap: 10 }}>
              <View style={styles.rowWrap}>
                <Badge label={commandStateLabel(vm.summary.state)} tone={stateTone(vm.summary.state)} />
                <Badge label={vm.summary.kind} tone="muted" />
                {vm.summary.repo ? <Badge label={vm.summary.repo} tone="muted" /> : null}
                {vm.summary.howLabel ? <Badge label={vm.summary.howLabel} tone="critical" /> : null}
              </View>
              {vm.summary.description ? (
                <Text style={[styles.desc, { color: palette.foreground }]}>{vm.summary.description}</Text>
              ) : null}
              <Text style={[styles.argv, { color: palette.mutedForeground }]} selectable>
                {vm.summary.argv}
              </Text>
              {vm.summary.progress?.status ? (
                <Text style={[styles.progressText, { color: palette.primary }]}>
                  {vm.summary.progress.status}
                  {(vm.summary.progress.percent ?? 0) > 0 ? ` (${Math.round(vm.summary.progress.percent ?? 0)}%)` : ""}
                </Text>
              ) : null}
            </Card>

            <View style={styles.statGrid}>
              <StatTile
                label={vm.summary.endedAt ? "Duration" : "Running"}
                value={duration(vm.summary.seconds)}
                tone="ember"
              />
              {vm.summary.coldSeconds !== null ? (
                <StatTile
                  label="Speedup"
                  value={speedup(vm.summary.coldSeconds, vm.summary.seconds)}
                  foot={`cold ${duration(vm.summary.coldSeconds)}`}
                  tone="good"
                />
              ) : null}
              {vm.summary.exitLabel ? <StatTile label="Exit" value={vm.summary.exitLabel} /> : null}
            </View>

            <Card style={{ gap: 8 }}>
              {vm.summary.nodeHost ? <KeyValueRow label="Node" value={vm.summary.nodeHost} mono /> : null}
              {vm.summary.sessionId ? <KeyValueRow label="Session" value={vm.summary.sessionId} mono /> : null}
              {vm.summary.workspaceId ? <KeyValueRow label="Workspace" value={vm.summary.workspaceId} mono /> : null}
              <View style={styles.rowWrap}>
                {vm.summary.sessionId ? (
                  <Button
                    label="Open Session"
                    variant="secondary"
                    onPress={() => router.push(`/sessions/${encodeURIComponent(vm.summary!.sessionId)}`)}
                  />
                ) : null}
                {vm.summary.nodeHost ? (
                  <Button
                    label="Open Node"
                    variant="secondary"
                    onPress={() => router.push(`/nodes/${encodeURIComponent(vm.summary!.nodeHost)}`)}
                  />
                ) : null}
              </View>
            </Card>

            {(vm.summary.canPause || vm.summary.canResume || vm.summary.canStart || vm.summary.canStop) ? (
              <Card style={{ gap: 8 }}>
                <SectionHeader title="Controls" />
                <View style={styles.rowWrap}>
                  {vm.summary.canStart ? (
                    <Button label="Start now" loading={vm.start.isPending} onPress={() => vm.start.mutate(undefined)} />
                  ) : null}
                  {vm.summary.canPause ? (
                    <Button
                      label="Pause"
                      variant="secondary"
                      loading={vm.pause.isPending}
                      onPress={() => vm.pause.mutate("paused from mobile")}
                    />
                  ) : null}
                  {vm.summary.canResume ? (
                    <Button
                      label="Resume"
                      loading={vm.resume.isPending}
                      onPress={() => vm.resume.mutate("resumed from mobile")}
                    />
                  ) : null}
                  {vm.summary.canStop ? (
                    <Button
                      label="Stop"
                      variant="destructive"
                      loading={vm.stop.isPending}
                      onPress={() => vm.stop.mutate("stopped from mobile")}
                    />
                  ) : null}
                </View>
                {vm.stop.isError ? <ErrorBanner error={vm.stop.error} /> : null}
                {vm.pause.isError ? <ErrorBanner error={vm.pause.error} /> : null}
                {vm.resume.isError ? <ErrorBanner error={vm.resume.error} /> : null}
              </Card>
            ) : null}

            <SectionHeader
              title={`Output (${vm.lines.length} lines)`}
              subtitle={logQuery.trim() ? `${vm.matches.length} matching lines` : "Showing latest lines"}
            />
            <TextInputField
              value={logQuery}
              onChangeText={setLogQuery}
              placeholder="Filter log lines…"
              autoCapitalize="none"
              autoCorrect={false}
            />
            <Card style={{ backgroundColor: palette.popover }}>
              {vm.log.isError ? (
                <ErrorBanner error={vm.log.error} />
              ) : displayedLines.length === 0 ? (
                <Text style={[styles.logText, { color: palette.faint }]}>
                  {vm.log.isPending ? "Loading output…" : "(no output)"}
                </Text>
              ) : (
                <ScrollView horizontal showsHorizontalScrollIndicator>
                  <Text style={[styles.logText, { color: palette.foreground }]} selectable>
                    {displayedLines.map((l) => l.text).join("\n")}
                  </Text>
                </ScrollView>
              )}
            </Card>

            <Button
              label="Open in Browser"
              variant="ghost"
              onPress={() =>
                void WebBrowser.openBrowserAsync(formatHotbedUrl({ kind: "command", id: id ?? "" }, controllerUrl))
              }
            />
          </>
        )}
      </ScrollView>
    </>
  );
}

const styles = StyleSheet.create({
  scroll: {
    padding: 16,
    gap: 12,
  },
  rowWrap: {
    flexDirection: "row",
    flexWrap: "wrap",
    gap: 8,
  },
  desc: {
    fontSize: 16,
    fontWeight: "600",
    lineHeight: 22,
  },
  argv: {
    fontFamily: MONO_FONT,
    fontSize: 12,
    lineHeight: 18,
  },
  progressText: {
    fontFamily: MONO_FONT,
    fontSize: 12,
    fontWeight: "600",
  },
  statGrid: {
    flexDirection: "row",
    flexWrap: "wrap",
    gap: 10,
  },
  logText: {
    fontFamily: MONO_FONT,
    fontSize: 11.5,
    lineHeight: 17,
  },
});
