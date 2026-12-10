import { useState } from "react";
import { RefreshControl, ScrollView, StyleSheet, Text, View } from "react-native";
import { Stack, useLocalSearchParams } from "expo-router";
import * as WebBrowser from "expo-web-browser";
import {
  CIRerunMode,
  durationMs,
  formatCIETA,
  formatHotbedUrl,
  liveElapsedMs,
  useCIRunDetailViewModel,
} from "@hotbed/core";
import { useMobileSession } from "../../src/auth/SessionProvider";
import {
  Badge,
  Button,
  Card,
  Chip,
  ChipRow,
  EmptyState,
  ErrorBanner,
  KeyValueRow,
  LoadingView,
  MONO_FONT,
  SectionHeader,
  type Tone,
} from "../../src/components/ui";
import { useTheme } from "../../src/theme/ThemeProvider";

function ciTone(status: string, conclusion: string): Tone {
  const s = conclusion || status;
  if (s === "failure") return "critical";
  if (s === "running" || s === "queued") return "ember";
  if (s === "success") return "good";
  return "muted";
}

export default function CIRunDetailScreen() {
  const { palette } = useTheme();
  const { controllerUrl } = useMobileSession();
  const { id, job } = useLocalSearchParams<{ id: string; job?: string }>();
  const [selectedJob, setSelectedJob] = useState<string | undefined>(job);

  const vm = useCIRunDetailViewModel(id ?? "", selectedJob, true);

  return (
    <>
      <Stack.Screen options={{ title: `CI ${id?.slice(0, 10) ?? ""}` }} />
      <ScrollView
        style={{ flex: 1, backgroundColor: palette.background }}
        contentContainerStyle={styles.scroll}
        refreshControl={
          <RefreshControl refreshing={vm.query.isRefetching} onRefresh={() => void vm.refetch()} tintColor={palette.primary} />
        }
      >
        {vm.query.isError ? <ErrorBanner error={vm.query.error} /> : null}
        {vm.query.isPending && !vm.run ? (
          <LoadingView label={`Loading CI run ${id}…`} />
        ) : !vm.run ? (
          <EmptyState message={`CI run ${id} was not found.`} />
        ) : (
          <>
            <Card style={{ gap: 8 }}>
              <View style={styles.rowWrap}>
                <Badge label={vm.run.conclusion || vm.run.status} tone={ciTone(vm.run.status, vm.run.conclusion)} />
                {vm.run.project ? <Badge label={vm.run.project} tone="muted" /> : null}
                {vm.run.event ? <Badge label={vm.run.event} tone="muted" /> : null}
              </View>
              <Text style={[styles.title, { color: palette.foreground }]}>
                {vm.run.workflowName || vm.run.workflowFile || vm.run.id}
              </Text>
              <KeyValueRow label="Ref" value={vm.run.ref || "—"} mono />
              <KeyValueRow label="Commit" value={vm.run.sha ? vm.run.sha.slice(0, 12) : "—"} mono />
              <KeyValueRow
                label="Elapsed"
                value={durationMs(liveElapsedMs(vm.run.status, vm.run.startedAt, vm.run.durationMs, vm.nowMs))}
                mono
              />

              <View style={styles.rowWrap}>
                {vm.isRunActive ? (
                  <Button
                    label="Cancel run"
                    variant="destructive"
                    loading={vm.cancel.isPending}
                    onPress={() => vm.cancel.mutate()}
                  />
                ) : null}
                {vm.jobs.some((j) => j.conclusion === "failure") ? (
                  <Button
                    label="Rerun failed jobs"
                    variant="secondary"
                    loading={vm.rerun.isPending}
                    onPress={() => vm.rerun.mutate({ mode: CIRerunMode.CI_RERUN_MODE_FAILED })}
                  />
                ) : null}
              </View>
              {vm.cancel.isError ? <ErrorBanner error={vm.cancel.error} /> : null}
              {vm.rerun.isError ? <ErrorBanner error={vm.rerun.error} /> : null}
            </Card>

            <SectionHeader title={`Jobs (${vm.jobs.length})`} />
            <ChipRow>
              {vm.jobs.map((j) => (
                <Chip
                  key={j.id}
                  label={`${j.name || j.jobKey} (${j.conclusion || j.status})`}
                  active={vm.selectedJobId === j.id}
                  onPress={() => setSelectedJob(j.id)}
                />
              ))}
            </ChipRow>

            {vm.selectedJob ? (
              <>
                <Card style={{ gap: 6 }}>
                  <View style={styles.rowBetween}>
                    <Text style={[styles.jobTitle, { color: palette.foreground }]}>
                      {vm.selectedJob.name || vm.selectedJob.jobKey}
                    </Text>
                    <Badge
                      label={vm.selectedJob.conclusion || vm.selectedJob.status}
                      tone={ciTone(vm.selectedJob.status, vm.selectedJob.conclusion)}
                    />
                  </View>
                  <Text style={[styles.mono, { color: palette.mutedForeground }]}>
                    {(() => {
                      const elapsed = liveElapsedMs(
                        vm.selectedJob.status,
                        vm.selectedJob.startedAt,
                        vm.selectedJob.durationMs,
                        vm.nowMs,
                      );
                      const eta = formatCIETA({
                        status: vm.selectedJob.status,
                        elapsedMs: elapsed,
                        estimatedTotalMs: Number(vm.selectedJob.estimatedDurationMs ?? 0n),
                        endedAt: Number(vm.selectedJob.endedAt ?? 0n),
                        nowMs: vm.nowMs,
                      });
                      return `${durationMs(elapsed)} · ${eta.label}`;
                    })()}
                  </Text>
                  <Button
                    label="Rerun this job"
                    variant="ghost"
                    loading={vm.rerun.isPending}
                    onPress={() =>
                      vm.rerun.mutate({
                        mode: CIRerunMode.CI_RERUN_MODE_SINGLE,
                        jobId: vm.selectedJob!.id,
                        jobKey: vm.selectedJob!.jobKey,
                      })
                    }
                  />
                </Card>

                <SectionHeader title="Job Log" />
                <Card style={{ backgroundColor: palette.popover }}>
                  {vm.logQuery.isError ? (
                    <ErrorBanner error={vm.logQuery.error} />
                  ) : !vm.logText ? (
                    <Text style={[styles.logText, { color: palette.faint }]}>
                      {vm.logQuery.isPending ? "Loading log…" : "(no log output yet)"}
                    </Text>
                  ) : (
                    <ScrollView horizontal showsHorizontalScrollIndicator>
                      <Text style={[styles.logText, { color: palette.foreground }]} selectable>
                        {vm.logText.slice(-30_000)}
                      </Text>
                    </ScrollView>
                  )}
                </Card>
              </>
            ) : null}

            <Button
              label="Open in Browser"
              variant="ghost"
              onPress={() =>
                void WebBrowser.openBrowserAsync(formatHotbedUrl({ kind: "ciRun", id: id ?? "" }, controllerUrl))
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
    gap: 8,
  },
  rowWrap: {
    flexDirection: "row",
    flexWrap: "wrap",
    gap: 8,
  },
  title: {
    fontSize: 18,
    fontWeight: "700",
  },
  jobTitle: {
    fontSize: 15,
    fontWeight: "700",
    flex: 1,
  },
  mono: {
    fontFamily: MONO_FONT,
    fontSize: 11.5,
  },
  logText: {
    fontFamily: MONO_FONT,
    fontSize: 11.5,
    lineHeight: 17,
  },
});
