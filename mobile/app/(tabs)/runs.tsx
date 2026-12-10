import { useState } from "react";
import { RefreshControl, ScrollView, StyleSheet, Text, View } from "react-native";
import { SafeAreaView } from "react-native-safe-area-context";
import { useLocalSearchParams, useRouter } from "expo-router";
import {
  ago,
  COMMAND_STATE_FILTERS,
  CommandState,
  commandStateLabel,
  duration,
  durationMs,
  endedExit,
  liveElapsedMs,
  nodeName,
  remoteName,
  REVIEW_STATE_LABEL,
  ReviewState,
  SESSION_STATUS_LABEL,
  sessionStatus,
  toResolve,
  useCIRunsViewModel,
  useCommandsViewModel,
  useReviewsViewModel,
  useSessionsViewModel,
  versionLine,
  type CommandStateSlug,
  type ReviewsTab,
} from "@hotbed/core";
import { ProjectBar } from "../../src/components/ProjectBar";
import {
  Badge,
  Card,
  Chip,
  ChipRow,
  EmptyState,
  LoadingView,
  MONO_FONT,
  SectionHeader,
  SegmentedControl,
  StatTile,
  TextInputField,
  type Tone,
} from "../../src/components/ui";
import { useTheme } from "../../src/theme/ThemeProvider";

type WorkView = "commands" | "sessions" | "reviews" | "ci";

function commandTone(s: CommandState): Tone {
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

function reviewTone(s: ReviewState): Tone {
  switch (s) {
    case ReviewState.IN_PROGRESS:
      return "ember";
    case ReviewState.DONE:
      return "good";
    case ReviewState.FAILED:
      return "critical";
    default:
      return "muted";
  }
}

function ciTone(status: string, conclusion: string): Tone {
  const s = conclusion || status;
  if (s === "failure") return "critical";
  if (s === "running" || s === "queued") return "ember";
  if (s === "success") return "good";
  return "muted";
}

export default function WorkTabScreen() {
  const { palette } = useTheme();
  const router = useRouter();
  const params = useLocalSearchParams<{
    view?: WorkView;
    state?: CommandStateSlug | "live";
    node?: string;
    repo?: string;
    outcome?: "failed" | "succeeded";
    tab?: ReviewsTab;
    q?: string;
  }>();

  const [view, setView] = useState<WorkView>(
    params.view === "sessions" || params.view === "reviews" || params.view === "ci" ? params.view : "commands",
  );
  const [cmdState, setCmdState] = useState<CommandStateSlug | "live">(params.state ?? "live");
  const [sessionQ, setSessionQ] = useState(params.q ?? "");
  const [reviewTab, setReviewTab] = useState<ReviewsTab>(params.tab ?? "open");
  const [refreshing, setRefreshing] = useState(false);

  const cmdVm = useCommandsViewModel({
    state: cmdState,
    node: params.node,
    repo: params.repo,
    outcome: params.outcome,
  });
  const sessVm = useSessionsViewModel({ q: sessionQ });
  const revVm = useReviewsViewModel({ tab: reviewTab });
  const ciVm = useCIRunsViewModel();

  const onRefresh = async () => {
    setRefreshing(true);
    try {
      if (view === "commands") await cmdVm.refetch();
      else if (view === "sessions") await sessVm.refetch();
      else if (view === "reviews") await revVm.refetch();
      else await ciVm.refetch();
    } finally {
      setRefreshing(false);
    }
  };

  return (
    <SafeAreaView style={[styles.root, { backgroundColor: palette.background }]} edges={["top"]}>
      <ProjectBar title="Work" />

      <View style={styles.controls}>
        <SegmentedControl
          value={view}
          onChange={setView}
          items={[
            { value: "commands", label: "Cmds", badge: cmdVm.derived?.live.length },
            { value: "sessions", label: "Sessions", badge: sessVm.derived?.live.length },
            { value: "reviews", label: "Reviews", badge: revVm.derived.openReviews.length },
            { value: "ci", label: "CI", badge: ciVm.stats.running },
          ]}
        />
      </View>

      <ScrollView
        contentContainerStyle={styles.scroll}
        refreshControl={<RefreshControl refreshing={refreshing} onRefresh={onRefresh} tintColor={palette.primary} />}
      >
        {view === "commands" ? (
          !cmdVm.derived ? (
            <LoadingView label="Loading commands…" />
          ) : (
            <>
              <View style={styles.statGrid}>
                <StatTile label="Running" value={cmdVm.derived.running} tone="ember" />
                <StatTile label="Queued" value={cmdVm.derived.waiting.length} />
                <StatTile label="Parked" value={cmdVm.derived.parked} tone="frost" />
                <StatTile label="24h Saved" value={duration(cmdVm.derived.day.saved)} tone="good" />
              </View>

              <ChipRow>
                {COMMAND_STATE_FILTERS.map((f) => (
                  <Chip key={f.id} label={f.label} active={cmdState === f.id} onPress={() => setCmdState(f.id)} />
                ))}
              </ChipRow>

              <SectionHeader title={`Live (${cmdVm.derived.live.length})`} />
              {cmdVm.derived.live.length === 0 ? (
                <EmptyState message="No live commands match this filter." />
              ) : (
                cmdVm.derived.live.map((c) => {
                  const elapsed = Math.max(0, (cmdVm.derived!.nowMs - Number(c.startedAt ?? c.queuedAt)) / 1000);
                  return (
                    <Card key={c.id} onPress={() => router.push(`/commands/${encodeURIComponent(c.id)}`)}>
                      <View style={styles.rowBetween}>
                        <View style={styles.badges}>
                          <Badge label={commandStateLabel(c.state)} tone={commandTone(c.state)} />
                          {c.repo ? <Badge label={c.repo} tone="muted" /> : null}
                          {c.nodeId ? <Badge label={nodeName(cmdVm.derived!.s, c.nodeId)} tone="muted" /> : null}
                        </View>
                        <Text style={[styles.mono, { color: palette.primary }]}>{duration(elapsed)}</Text>
                      </View>
                      <Text style={[styles.cmdLine, { color: palette.foreground }]} numberOfLines={2}>
                        {c.description || c.argv}
                      </Text>
                      {c.progress?.status ? (
                        <Text style={[styles.subText, { color: palette.primary }]} numberOfLines={1}>
                          {c.progress.status}
                          {(c.progress.percent ?? 0) > 0 ? ` (${Math.round(c.progress.percent ?? 0)}%)` : ""}
                        </Text>
                      ) : c.reason ? (
                        <Text style={[styles.subText, { color: palette.mutedForeground }]} numberOfLines={1}>
                          {c.reason}
                        </Text>
                      ) : null}
                    </Card>
                  );
                })
              )}

              <SectionHeader title={`Recent ended (${cmdVm.derived.visibleEnded.length})`} subtitle="Last 24 hours, newest first" />
              {cmdVm.derived.visibleEnded.length === 0 ? (
                <EmptyState message="No ended commands in the last 24 hours." />
              ) : (
                cmdVm.derived.visibleEnded.map((c) => (
                  <Card key={c.id} onPress={() => router.push(`/commands/${encodeURIComponent(c.id)}`)}>
                    <View style={styles.rowBetween}>
                      <View style={styles.badges}>
                        <Badge label={commandStateLabel(c.state)} tone={commandTone(c.state)} />
                        {c.repoId ? <Badge label={c.repoId} tone="muted" /> : null}
                        {c.state === CommandState.FAILED ? <Badge label={`exit ${endedExit(c)}`} tone="critical" /> : null}
                      </View>
                      <Text style={[styles.mono, { color: palette.mutedForeground }]}>
                        {duration(c.seconds)} · {ago(c.endedAt, cmdVm.derived!.nowMs)}
                      </Text>
                    </View>
                    <Text style={[styles.cmdLine, { color: palette.foreground }]} numberOfLines={2}>
                      {c.description || c.argv}
                    </Text>
                  </Card>
                ))
              )}
            </>
          )
        ) : view === "sessions" ? (
          !sessVm.derived ? (
            <LoadingView label="Loading sessions…" />
          ) : (
            <>
              <View style={styles.statGrid}>
                <StatTile label="Live" value={sessVm.derived.live.length} tone="ember" foot={`${sessVm.derived.working} working`} />
                <StatTile label="Ended today" value={sessVm.derived.ended.length} foot={`${sessVm.derived.abandoned} abandoned`} />
              </View>

              <TextInputField
                value={sessionQ}
                onChangeText={setSessionQ}
                placeholder="Search session, model, project, node…"
                autoCapitalize="none"
                autoCorrect={false}
              />

              <SectionHeader title={`Live (${sessVm.derived.shownLive.length})`} />
              {sessVm.derived.shownLive.length === 0 ? (
                <EmptyState message="No live sessions." />
              ) : (
                sessVm.derived.shownLive.map((sess) => {
                  const st = sessionStatus(sessVm.derived!.s, sess);
                  return (
                    <Card key={sess.id} onPress={() => router.push(`/sessions/${encodeURIComponent(sess.id)}`)}>
                      <View style={styles.rowBetween}>
                        <View style={styles.badges}>
                          <Text style={[styles.titleMono, { color: palette.foreground }]}>{sess.id}</Text>
                          <Badge label={SESSION_STATUS_LABEL[st]} tone={st === "working" ? "ember" : "muted"} />
                        </View>
                        <Text style={[styles.mono, { color: palette.faint }]}>{ago(sess.lastActiveAt, sessVm.derived!.now)}</Text>
                      </View>
                      <Text style={[styles.subText, { color: palette.mutedForeground }]} numberOfLines={1}>
                        {[sess.project, sess.model, sess.agent].filter(Boolean).join(" · ")}
                      </Text>
                    </Card>
                  );
                })
              )}

              <SectionHeader title={`Ended (${sessVm.derived.shownEnded.length})`} />
              {sessVm.derived.shownEnded.slice(0, 25).map((sess) => {
                const st = sessionStatus(sessVm.derived!.s, sess);
                return (
                  <Card key={sess.id} onPress={() => router.push(`/sessions/${encodeURIComponent(sess.id)}`)}>
                    <View style={styles.rowBetween}>
                      <View style={styles.badges}>
                        <Text style={[styles.titleMono, { color: palette.foreground }]}>{sess.id}</Text>
                        <Badge label={SESSION_STATUS_LABEL[st]} tone="muted" />
                      </View>
                      <Text style={[styles.mono, { color: palette.faint }]}>
                        {sess.endedAt !== undefined ? ago(sess.endedAt, sessVm.derived!.now) : ""}
                      </Text>
                    </View>
                    <Text style={[styles.subText, { color: palette.mutedForeground }]} numberOfLines={1}>
                      {[sess.project, sess.model, sess.endReason].filter(Boolean).join(" · ")}
                    </Text>
                  </Card>
                );
              })}
            </>
          )
        ) : view === "reviews" ? (
          <>
            <ChipRow>
              {(["open", "closed", "all"] as const).map((t) => (
                <Chip
                  key={t}
                  label={t}
                  count={t === "open" ? revVm.derived.openReviews.length : undefined}
                  active={reviewTab === t}
                  onPress={() => setReviewTab(t)}
                />
              ))}
            </ChipRow>

            {revVm.list.isPending && revVm.derived.filtered.length === 0 ? (
              <LoadingView label="Loading reviews…" />
            ) : revVm.derived.filtered.length === 0 ? (
              <EmptyState message={`No ${reviewTab} reviews.`} />
            ) : (
              revVm.derived.filtered.map((r) => {
                const unresolved = toResolve(r);
                return (
                  <Card key={r.id} onPress={() => router.push(`/reviews/${r.id}`)}>
                    <View style={styles.rowBetween}>
                      <View style={styles.badges}>
                        <Text style={[styles.mono, { color: palette.primary, fontWeight: "700" }]}>#{r.id}</Text>
                        <Badge label={REVIEW_STATE_LABEL[r.state] ?? "review"} tone={reviewTone(r.state)} />
                        {unresolved > 0 ? <Badge label={`${unresolved} open`} tone="warning" /> : null}
                      </View>
                      <Text style={[styles.mono, { color: palette.faint }]}>
                        {ago(r.updatedAt, revVm.derived.now)}
                      </Text>
                    </View>
                    <Text style={[styles.cardTitle, { color: palette.foreground }]} numberOfLines={2}>
                      {r.title}
                    </Text>
                    <Text style={[styles.subText, { color: palette.mutedForeground }]} numberOfLines={1}>
                      {[r.project, r.repo ? remoteName(r.repo) : "", versionLine(r)].filter(Boolean).join(" · ")}
                    </Text>
                  </Card>
                );
              })
            )}
          </>
        ) : (
          <>
            <View style={styles.statGrid}>
              <StatTile label="Running" value={ciVm.stats.running} tone="ember" />
              <StatTile label="Failed" value={ciVm.stats.failed} tone={ciVm.stats.failed > 0 ? "critical" : "good"} />
            </View>
            {ciVm.runsQuery.isPending && ciVm.runs.length === 0 ? (
              <LoadingView label="Loading CI runs…" />
            ) : ciVm.runs.length === 0 ? (
              <EmptyState message="No CI runs yet." />
            ) : (
              ciVm.runs.map((run) => {
                const elapsed = liveElapsedMs(run.status, run.startedAt, run.durationMs, ciVm.nowMs);
                return (
                  <Card key={run.id} onPress={() => router.push(`/ci/${encodeURIComponent(run.id)}`)}>
                    <View style={styles.rowBetween}>
                      <View style={styles.badges}>
                        <Badge label={run.conclusion || run.status} tone={ciTone(run.status, run.conclusion)} />
                        {run.project ? <Badge label={run.project} tone="muted" /> : null}
                      </View>
                      <Text style={[styles.mono, { color: palette.mutedForeground }]}>{durationMs(elapsed)}</Text>
                    </View>
                    <Text style={[styles.cardTitle, { color: palette.foreground }]} numberOfLines={2}>
                      {run.workflowName || run.workflowFile || run.id}
                    </Text>
                    <Text style={[styles.subText, { color: palette.mutedForeground }]} numberOfLines={1}>
                      {[run.ref, run.sha.slice(0, 8), run.event].filter(Boolean).join(" · ")}
                    </Text>
                  </Card>
                );
              })
            )}
          </>
        )}
      </ScrollView>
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
  badges: {
    flexDirection: "row",
    alignItems: "center",
    flexWrap: "wrap",
    gap: 6,
    flex: 1,
  },
  mono: {
    fontFamily: MONO_FONT,
    fontSize: 11,
  },
  titleMono: {
    fontFamily: MONO_FONT,
    fontSize: 13.5,
    fontWeight: "700",
  },
  cmdLine: {
    fontFamily: MONO_FONT,
    fontSize: 12.5,
    lineHeight: 18,
  },
  cardTitle: {
    fontSize: 14.5,
    fontWeight: "600",
    lineHeight: 20,
  },
  subText: {
    fontFamily: MONO_FONT,
    fontSize: 11,
  },
});
