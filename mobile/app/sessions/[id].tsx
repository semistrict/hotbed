import { ScrollView, StyleSheet, Text, View } from "react-native";
import { Stack, useLocalSearchParams, useRouter } from "expo-router";
import * as WebBrowser from "expo-web-browser";
import {
  ago,
  CommandState,
  commandStateLabel,
  duration,
  formatHotbedUrl,
  nodeName,
  priorityLabel,
  useSessionDetailViewModel,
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
  type Tone,
} from "../../src/components/ui";
import { confirmAction } from "../../src/platform";
import { useTheme } from "../../src/theme/ThemeProvider";

function cmdTone(s: CommandState): Tone {
  switch (s) {
    case CommandState.RUNNING:
      return "ember";
    case CommandState.SUCCEEDED:
      return "good";
    case CommandState.FAILED:
      return "critical";
    case CommandState.PARKED:
    case CommandState.PAUSED:
      return "frost";
    default:
      return "muted";
  }
}

export default function SessionDetailScreen() {
  const { palette } = useTheme();
  const { controllerUrl } = useMobileSession();
  const router = useRouter();
  const { id } = useLocalSearchParams<{ id: string }>();
  const vm = useSessionDetailViewModel(id ?? "");

  const confirmEnd = () => {
    confirmAction("End session?", `End session ${id}? Its workspaces will be released.`, "End session", () =>
      vm.endSession.mutate(),
    );
  };

  return (
    <>
      <Stack.Screen options={{ title: id ?? "Session" }} />
      <ScrollView style={{ flex: 1, backgroundColor: palette.background }} contentContainerStyle={styles.scroll}>
        {vm.lookup.state === "pending" ? (
          <LoadingView label={`Loading session ${id}…`} />
        ) : vm.lookup.state === "missing" ? (
          <EmptyState message={`Session ${id} was not found.`} />
        ) : vm.lookup.state === "failed" ? (
          <ErrorBanner error={vm.lookup.error} />
        ) : !vm.detail ? null : (
          <>
            <Card style={{ gap: 8 }}>
              <View style={styles.rowWrap}>
                <Badge label={vm.detail.statusLabel} tone={vm.detail.status === "working" ? "ember" : "muted"} />
                {vm.detail.session.project ? <Badge label={vm.detail.session.project} tone="muted" /> : null}
                {vm.detail.persistentAgent ? <Badge label={vm.detail.persistentAgent.slug} tone="frost" /> : null}
              </View>
              <KeyValueRow label="Session" value={vm.detail.session.id} mono />
              {vm.detail.session.agent ? <KeyValueRow label="Host" value={vm.detail.session.agent} mono /> : null}
              {vm.detail.session.model ? <KeyValueRow label="Model" value={vm.detail.session.model} mono /> : null}
              {vm.detail.isLive && vm.detail.session.priority !== 0 ? (
                <KeyValueRow label="Priority" value={priorityLabel(vm.detail.session.priority)} />
              ) : null}
              <KeyValueRow label="Last active" value={ago(vm.detail.session.lastActiveAt, vm.detail.now)} mono />
              {vm.detail.isLive ? (
                <KeyValueRow label="Idle left" value={duration(vm.detail.idleLeftMs / 1000)} mono />
              ) : vm.detail.session.endReason ? (
                <KeyValueRow label="End reason" value={vm.detail.session.endReason} />
              ) : null}
              {vm.detail.isLive ? (
                <Button
                  label="End Session"
                  variant="destructive"
                  loading={vm.endSession.isPending}
                  onPress={confirmEnd}
                />
              ) : null}
              {vm.endSession.isError ? <ErrorBanner error={vm.endSession.error} /> : null}
            </Card>

            <View style={styles.statGrid}>
              <StatTile label="Duration" value={duration(vm.detail.lastedSeconds)} />
              <StatTile label="Commands" value={vm.detail.rows.length} foot={`${vm.detail.failed} failed`} />
              <StatTile label="Saved" value={duration(vm.detail.savedSeconds)} tone="ember" />
            </View>

            {vm.detail.workspacesByNode.length > 0 ? (
              <>
                <SectionHeader title="Workspaces by node" />
                <Card style={{ gap: 8 }}>
                  {vm.detail.workspacesByNode.map((g) => (
                    <View key={g.nodeId} style={styles.wsRow}>
                      <Text style={[styles.mono, { color: palette.foreground, fontWeight: "700" }]}>
                        {nodeName(vm.detail!.s, g.nodeId)}
                      </Text>
                      <Text style={[styles.mono, { color: palette.mutedForeground }]}>
                        {g.live.length} live · {g.released} released
                      </Text>
                    </View>
                  ))}
                </Card>
              </>
            ) : null}

            <SectionHeader title={`Commands (${vm.detail.rows.length})`} />
            {vm.detail.rows.length === 0 ? (
              <EmptyState message="No commands recorded for this session." />
            ) : (
              vm.detail.rows.slice(0, 40).map((row) => (
                <Card key={row.id} onPress={() => router.push(`/commands/${encodeURIComponent(row.id)}`)}>
                  <View style={styles.wsRow}>
                    <View style={styles.rowWrap}>
                      <Badge label={commandStateLabel(row.state)} tone={cmdTone(row.state)} />
                      {row.repoId ? <Badge label={row.repoId} tone="muted" /> : null}
                    </View>
                    <Text style={[styles.mono, { color: palette.mutedForeground }]}>{duration(row.seconds)}</Text>
                  </View>
                  <Text style={[styles.cmdLine, { color: palette.foreground }]} numberOfLines={2}>
                    {row.description || row.argv}
                  </Text>
                </Card>
              ))
            )}

            <Button
              label="Open in Browser"
              variant="ghost"
              onPress={() =>
                void WebBrowser.openBrowserAsync(formatHotbedUrl({ kind: "session", id: id ?? "" }, controllerUrl))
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
    gap: 6,
  },
  statGrid: {
    flexDirection: "row",
    flexWrap: "wrap",
    gap: 10,
  },
  wsRow: {
    flexDirection: "row",
    justifyContent: "space-between",
    alignItems: "center",
    gap: 8,
  },
  mono: {
    fontFamily: MONO_FONT,
    fontSize: 11.5,
  },
  cmdLine: {
    fontFamily: MONO_FONT,
    fontSize: 12,
    lineHeight: 18,
  },
});
