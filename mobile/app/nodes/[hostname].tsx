import { Alert, RefreshControl, ScrollView, StyleSheet, Text, View } from "react-native";
import { Stack, useLocalSearchParams, useRouter } from "expo-router";
import * as WebBrowser from "expo-web-browser";
import {
  baseStateLabel,
  bytes,
  commandStateLabel,
  formatHotbedUrl,
  percent,
  useNodeDetailViewModel,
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
  ProgressBar,
  SectionHeader,
} from "../../src/components/ui";
import { useTheme } from "../../src/theme/ThemeProvider";

export default function NodeDetailScreen() {
  const { palette } = useTheme();
  const { controllerUrl } = useMobileSession();
  const router = useRouter();
  const { hostname } = useLocalSearchParams<{ hostname: string }>();
  const vm = useNodeDetailViewModel(hostname ?? "");

  const confirmRetire = () => {
    Alert.alert("Retire node?", `Retire offline node ${hostname} from the cluster?`, [
      { text: "Cancel", style: "cancel" },
      {
        text: "Retire",
        style: "destructive",
        onPress: () => vm.retire.mutate(hostname ?? "", { onSuccess: () => router.back() }),
      },
    ]);
  };

  return (
    <>
      <Stack.Screen options={{ title: hostname ?? "Node" }} />
      <ScrollView
        style={{ flex: 1, backgroundColor: palette.background }}
        contentContainerStyle={styles.scroll}
        refreshControl={
          <RefreshControl refreshing={false} onRefresh={() => void vm.refetch()} tintColor={palette.primary} />
        }
      >
        {!vm.snapshot && vm.isLoading ? (
          <LoadingView label={`Loading node ${hostname}…`} />
        ) : !vm.detail ? (
          <EmptyState message={`Node ${hostname} was not found.`} />
        ) : (
          <>
            <Card style={{ gap: 10 }}>
              <View style={styles.rowWrap}>
                <Badge
                  label={vm.detail.summary.online ? "online" : "offline"}
                  tone={vm.detail.summary.online ? "good" : "muted"}
                />
                {vm.detail.summary.arch ? <Badge label={vm.detail.summary.arch} tone="muted" /> : null}
                {vm.detail.summary.holding ? <Badge label="holding new work" tone="warning" /> : null}
                {vm.detail.node.draining ? <Badge label="draining" tone="frost" /> : null}
              </View>
              {vm.detail.summary.holdingReason ? (
                <Text style={[styles.mono, { color: palette.warningInk }]}>{vm.detail.summary.holdingReason}</Text>
              ) : null}

              <View style={{ gap: 8 }}>
                <View style={{ gap: 4 }}>
                  <Text style={[styles.mono, { color: palette.mutedForeground }]}>
                    CPU {percent(vm.detail.summary.cpuBusy)} ({vm.detail.summary.cores} cores)
                  </Text>
                  <ProgressBar value={vm.detail.summary.cpuBusy} />
                </View>
                <View style={{ gap: 4 }}>
                  <Text style={[styles.mono, { color: palette.mutedForeground }]}>
                    RAM {bytes(vm.detail.summary.memUsed)} / {bytes(vm.detail.summary.memBytes)} ({percent(vm.detail.summary.memRatio)})
                  </Text>
                  <ProgressBar value={vm.detail.summary.memRatio} />
                </View>
                {vm.detail.summary.swapBytes > 0 ? (
                  <View style={{ gap: 4 }}>
                    <Text style={[styles.mono, { color: palette.mutedForeground }]}>
                      Swap {bytes(vm.detail.summary.swapUsed)} / {bytes(vm.detail.summary.swapBytes)}
                    </Text>
                    <ProgressBar value={vm.detail.summary.swapRatio} color={palette.frost} />
                  </View>
                ) : null}
                {vm.detail.summary.diskTotal > 0 ? (
                  <View style={{ gap: 4 }}>
                    <Text style={[styles.mono, { color: palette.mutedForeground }]}>
                      Disk {bytes(vm.detail.summary.diskFree)} free of {bytes(vm.detail.summary.diskTotal)}
                    </Text>
                    <ProgressBar value={vm.detail.summary.diskUsedRatio} />
                  </View>
                ) : null}
              </View>

              {vm.detail.node.resources?.version ? (
                <KeyValueRow label="Version" value={vm.detail.node.resources.version} mono />
              ) : null}
              <KeyValueRow label="PSI memory" value={`${vm.detail.summary.psiMemory.toFixed(1)}%`} mono />

              <View style={styles.rowWrap}>
                {vm.detail.node.draining ? (
                  <Button
                    label="Uncordon"
                    loading={vm.uncordon.isPending}
                    onPress={() => vm.uncordon.mutate(vm.detail!.node.hostname)}
                  />
                ) : vm.detail.summary.online ? (
                  <Button
                    label="Drain node"
                    variant="secondary"
                    loading={vm.drain.isPending}
                    onPress={() => vm.drain.mutate({ node: vm.detail!.node.hostname, reason: "drained from mobile" })}
                  />
                ) : (
                  <Button
                    label="Retire node"
                    variant="destructive"
                    loading={vm.retire.isPending}
                    onPress={confirmRetire}
                  />
                )}
              </View>
              {vm.drain.isError ? <ErrorBanner error={vm.drain.error} /> : null}
              {vm.uncordon.isError ? <ErrorBanner error={vm.uncordon.error} /> : null}
              {vm.retire.isError ? <ErrorBanner error={vm.retire.error} /> : null}
            </Card>

            <SectionHeader title={`Active commands (${vm.detail.summary.activeCommands.length})`} />
            {vm.detail.summary.activeCommands.length === 0 ? (
              <EmptyState message="No active commands on this node." />
            ) : (
              vm.detail.summary.activeCommands.map((c) => (
                <Card key={c.id} onPress={() => router.push(`/commands/${encodeURIComponent(c.id)}`)}>
                  <View style={styles.rowWrap}>
                    <Badge label={commandStateLabel(c.state)} tone="ember" />
                    {c.repo ? <Badge label={c.repo} tone="muted" /> : null}
                  </View>
                  <Text style={[styles.cmdLine, { color: palette.foreground }]} numberOfLines={2}>
                    {c.description || c.argv}
                  </Text>
                </Card>
              ))
            )}

            <SectionHeader title={`Bases (${vm.detail.bases.length})`} />
            {vm.detail.bases.length === 0 ? (
              <EmptyState message="No warm bases on this node." />
            ) : (
              <Card style={{ gap: 8 }}>
                {vm.detail.bases.map((b) => (
                  <View key={b.id} style={styles.rowBetween}>
                    <Text style={[styles.mono, { color: palette.foreground, fontWeight: "700" }]}>
                      {b.project} g{b.generation}
                    </Text>
                    <Badge label={baseStateLabel(b.state)} tone="muted" />
                  </View>
                ))}
              </Card>
            )}

            <Button
              label="Open in Browser"
              variant="ghost"
              onPress={() =>
                void WebBrowser.openBrowserAsync(
                  formatHotbedUrl({ kind: "node", hostname: hostname ?? "" }, controllerUrl),
                )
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
  rowBetween: {
    flexDirection: "row",
    alignItems: "center",
    justifyContent: "space-between",
  },
  rowWrap: {
    flexDirection: "row",
    flexWrap: "wrap",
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
