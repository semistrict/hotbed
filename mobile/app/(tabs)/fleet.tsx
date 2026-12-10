import { useState } from "react";
import { RefreshControl, ScrollView, StyleSheet, Text, View } from "react-native";
import { SafeAreaView } from "react-native-safe-area-context";
import { useLocalSearchParams, useRouter } from "expo-router";
import {
  ago,
  bytes,
  compact,
  percent,
  speedup,
  useClusterViewModel,
} from "@hotbed/core";
import { ProjectBar } from "../../src/components/ProjectBar";
import {
  Badge,
  Card,
  EmptyState,
  LoadingView,
  MONO_FONT,
  ProgressBar,
  SectionHeader,
  SegmentedControl,
  StatTile,
} from "../../src/components/ui";
import { useTheme } from "../../src/theme/ThemeProvider";

export default function FleetTabScreen() {
  const { palette } = useTheme();
  const router = useRouter();
  const params = useLocalSearchParams<{ section?: "overview" | "nodes" }>();
  const [section, setSection] = useState<"overview" | "nodes">(params.section === "nodes" ? "nodes" : "overview");
  const [refreshing, setRefreshing] = useState(false);

  const vm = useClusterViewModel();

  const onRefresh = async () => {
    setRefreshing(true);
    try {
      await vm.refetch();
    } finally {
      setRefreshing(false);
    }
  };

  return (
    <SafeAreaView style={[styles.root, { backgroundColor: palette.background }]} edges={["top"]}>
      <ProjectBar title="Fleet" />

      <View style={styles.controls}>
        <SegmentedControl
          value={section}
          onChange={setSection}
          items={[
            { value: "overview", label: "Cluster" },
            { value: "nodes", label: "Nodes", badge: vm.derived?.now.online },
          ]}
        />
      </View>

      {!vm.derived ? (
        <LoadingView label="Loading fleet…" />
      ) : (
        <ScrollView
          contentContainerStyle={styles.scroll}
          refreshControl={<RefreshControl refreshing={refreshing} onRefresh={onRefresh} tintColor={palette.primary} />}
        >
          {section === "overview" ? (
            <>
              <View style={styles.statGrid}>
                <StatTile
                  label="Nodes"
                  value={vm.derived.now.online}
                  unit={`/ ${vm.derived.now.nodes}`}
                  foot={`${vm.derived.arm64Count} arm64 · ${vm.derived.amd64Count} x86`}
                />
                <StatTile
                  label="Cores busy"
                  value={vm.derived.now.coresBusy.toFixed(0)}
                  unit={`/ ${vm.derived.now.cores}`}
                />
                <StatTile
                  label="Memory"
                  value={(vm.derived.now.memoryUsed / 1024 ** 3).toFixed(0)}
                  unit="GiB"
                  foot={`of ${bytes(vm.derived.now.memory)}`}
                />
                <StatTile
                  label="Running"
                  value={vm.derived.now.running}
                  tone="ember"
                  foot={`${vm.derived.now.queued} queued · ${vm.derived.now.parked} parked`}
                />
                <StatTile
                  label="Median fork"
                  value={vm.derived.medianForkMillis}
                  unit="ms"
                  foot={`${compact(vm.derived.forks24h)} forks today`}
                />
                <StatTile
                  label="OOM kills"
                  value={vm.derived.oomKills24h}
                  tone={vm.derived.oomKills24h > 0 ? "critical" : "good"}
                  foot={`${vm.derived.parks24h} parks today`}
                />
              </View>

              <SectionHeader title="Copy-on-write storage" />
              <Card>
                <View style={styles.rowBetween}>
                  <Text style={[styles.bigNum, { color: palette.foreground }]}>{bytes(vm.derived.store.forks)}</Text>
                  <Text style={[styles.mono, { color: palette.mutedForeground }]}>
                    {vm.derived.store.workspaces} workspaces
                  </Text>
                </View>
                <Text style={[styles.bodyText, { color: palette.mutedForeground }]}>
                  {vm.derived.store.workspaces === 0 || vm.derived.store.asCopies <= 0
                    ? "No active workspaces yet."
                    : vm.derived.store.forks > 0 && vm.derived.store.asCopies >= vm.derived.store.forks
                      ? `Full copies would take ${bytes(vm.derived.store.asCopies)} (${speedup(vm.derived.store.asCopies, vm.derived.store.forks)} less via CoW forks).`
                      : `Full copies would take ${bytes(vm.derived.store.asCopies)}.`}
                </Text>
              </Card>

              <SectionHeader title="Warm bases" />
              {vm.derived.baseRows.length === 0 ? (
                <EmptyState message="No warm bases yet." />
              ) : (
                <Card style={{ gap: 10 }}>
                  {vm.derived.baseRows.map((row) => (
                    <View key={row.project} style={styles.baseRow}>
                      <Text style={[styles.nodeName, { color: palette.foreground }]}>{row.project}</Text>
                      <Text style={[styles.mono, { color: palette.faint }]}>g{row.generation}</Text>
                      <View style={{ flex: 1 }} />
                      <Text style={[styles.mono, { color: palette.mutedForeground }]}>{row.warm} warm</Text>
                      {row.failed > 0 ? <Badge label={`${row.failed} failed`} tone="critical" /> : null}
                      {row.building.length > 0 ? <Badge label="building" tone="ember" /> : null}
                    </View>
                  ))}
                </Card>
              )}

              <SectionHeader title="Recent activity" />
              {vm.derived.recentEvents.length === 0 ? (
                <EmptyState message="No recent cluster events." />
              ) : (
                <Card style={{ gap: 10 }}>
                  {vm.derived.recentEvents.slice(0, 12).map((ev, idx) => (
                    <View key={`${String(ev.at)}-${idx}`} style={styles.eventRow}>
                      <Text style={[styles.mono, { color: palette.faint, width: 54 }]}>
                        {ago(ev.at, vm.derived!.nowMs)}
                      </Text>
                      <Text style={[styles.eventText, { color: palette.foreground }]} numberOfLines={2}>
                        {ev.text || ev.kind}
                      </Text>
                    </View>
                  ))}
                </Card>
              )}
            </>
          ) : (
            <>
              {vm.derived.nodes.length === 0 ? (
                <EmptyState message="No nodes joined yet." />
              ) : (
                vm.derived.nodes.map((item) => {
                  const seriesColor =
                    item.colorIndex !== null ? palette.series[item.colorIndex] : palette.faint;
                  return (
                    <Card
                      key={item.node.id}
                      onPress={() => router.push(`/nodes/${encodeURIComponent(item.node.hostname)}`)}
                      style={!item.online ? { opacity: 0.65 } : undefined}
                    >
                      <View style={styles.rowBetween}>
                        <View style={styles.nodeTitleRow}>
                          <View style={[styles.colorBar, { backgroundColor: seriesColor }]} />
                          <Text style={[styles.nodeHeading, { color: palette.foreground }]}>{item.node.hostname}</Text>
                        </View>
                        <View style={styles.badges}>
                          {item.arch ? <Badge label={item.arch} tone="muted" /> : null}
                          <Badge label={item.online ? "online" : "offline"} tone={item.online ? "good" : "muted"} />
                          {item.holding ? <Badge label="holding" tone="warning" /> : null}
                        </View>
                      </View>

                      <View style={styles.meterGroup}>
                        <View style={styles.meterRow}>
                          <Text style={[styles.mono, { color: palette.mutedForeground }]}>
                            CPU {percent(item.cpuBusy)} ({item.cores}c)
                          </Text>
                          <ProgressBar value={item.cpuBusy} color={seriesColor} />
                        </View>
                        <View style={styles.meterRow}>
                          <Text style={[styles.mono, { color: palette.mutedForeground }]}>
                            RAM {bytes(item.memUsed)} / {bytes(item.memBytes)} ({percent(item.memRatio)})
                          </Text>
                          <ProgressBar value={item.memRatio} />
                        </View>
                      </View>

                      <Text style={[styles.mono, { color: palette.faint }]}>
                        {item.activeCommands.length} cmds · {item.activeWorkspacesCount} ws · {item.warmBasesCount} bases
                        {item.psiMemory > 0 ? ` · PSI ${item.psiMemory.toFixed(0)}%` : ""}
                      </Text>
                    </Card>
                  );
                })
              )}
            </>
          )}
        </ScrollView>
      )}
    </SafeAreaView>
  );
}

const styles = StyleSheet.create({
  root: {
    flex: 1,
  },
  controls: {
    paddingHorizontal: 16,
    paddingTop: 10,
    paddingBottom: 6,
  },
  scroll: {
    padding: 16,
    paddingTop: 8,
    gap: 10,
  },
  statGrid: {
    flexDirection: "row",
    flexWrap: "wrap",
    gap: 10,
  },
  rowBetween: {
    flexDirection: "row",
    alignItems: "center",
    justifyContent: "space-between",
    gap: 8,
  },
  bigNum: {
    fontSize: 28,
    fontWeight: "700",
    fontVariant: ["tabular-nums"],
  },
  bodyText: {
    fontSize: 13,
    lineHeight: 19,
  },
  mono: {
    fontFamily: MONO_FONT,
    fontSize: 11,
  },
  baseRow: {
    flexDirection: "row",
    alignItems: "center",
    gap: 8,
  },
  nodeName: {
    fontFamily: MONO_FONT,
    fontSize: 13,
    fontWeight: "600",
  },
  eventRow: {
    flexDirection: "row",
    gap: 8,
    alignItems: "flex-start",
  },
  eventText: {
    flex: 1,
    fontSize: 12.5,
    lineHeight: 18,
  },
  nodeTitleRow: {
    flexDirection: "row",
    alignItems: "center",
    gap: 8,
    flex: 1,
  },
  colorBar: {
    width: 14,
    height: 4,
    borderRadius: 999,
  },
  nodeHeading: {
    fontSize: 17,
    fontWeight: "700",
  },
  badges: {
    flexDirection: "row",
    gap: 6,
  },
  meterGroup: {
    gap: 8,
    marginVertical: 2,
  },
  meterRow: {
    gap: 4,
  },
});
