import { useState } from "react";
import { RefreshControl, ScrollView, StyleSheet, Text, View } from "react-native";
import { Stack, useLocalSearchParams } from "expo-router";
import * as WebBrowser from "expo-web-browser";
import {
  ago,
  ended,
  FindingDecision,
  FindingSeverity,
  formatHotbedUrl,
  numbered,
  quickLabel,
  QuickResponse,
  QUICKS,
  remoteName,
  REVIEW_STATE_LABEL,
  SEVERITIES,
  thread,
  useReviewDetailViewModel,
  versionLine,
  where,
  type Finding,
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
  TextInputField,
  type Tone,
} from "../../src/components/ui";
import { useTheme } from "../../src/theme/ThemeProvider";

function decisionMeta(d: FindingDecision): { label: string; tone: Tone } {
  switch (d) {
    case FindingDecision.ACCEPTED:
      return { label: "accepted", tone: "warning" };
    case FindingDecision.FIXED:
      return { label: "fixed", tone: "good" };
    case FindingDecision.DEFERRED:
      return { label: "deferred", tone: "frost" };
    case FindingDecision.DISMISSED:
    case FindingDecision.WONT_FIX:
    case FindingDecision.INVALID:
      return { label: "dismissed", tone: "muted" };
    default:
      return { label: "open", tone: "ember" };
  }
}

function severityTone(s: FindingSeverity): Tone {
  switch (s) {
    case FindingSeverity.IMPORTANT:
      return "critical";
    case FindingSeverity.PRE_EXISTING:
      return "warning";
    default:
      return "muted";
  }
}

function FindingCard({
  finding,
  onRespond,
  busy,
}: {
  finding: Finding;
  onRespond: (quick: QuickResponse, text: string) => void;
  busy: boolean;
}) {
  const { palette } = useTheme();
  const [replyOpen, setReplyOpen] = useState(false);
  const [replyText, setReplyText] = useState("");
  const dec = decisionMeta(finding.decision);

  return (
    <Card style={{ gap: 8 }}>
      <View style={styles.rowBetween}>
        <View style={styles.rowWrap}>
          <Text style={[styles.mono, { color: palette.primary, fontWeight: "700" }]}>F{finding.id}</Text>
          <Badge label={dec.label} tone={dec.tone} />
        </View>
      </View>
      <Text style={[styles.findingTitle, { color: palette.foreground }]}>{finding.title}</Text>
      {finding.summary ? (
        <Text style={[styles.bodyText, { color: palette.mutedForeground }]} selectable>
          {finding.summary}
        </Text>
      ) : null}
      {finding.failureScenario ? (
        <Text style={[styles.bodyText, { color: palette.faint }]} selectable>
          {finding.failureScenario}
        </Text>
      ) : null}

      {finding.locations.map((loc, idx) => {
        const excerptLines = numbered(loc);
        return (
          <View
            key={`${loc.path}-${idx}`}
            style={[styles.codeBox, { backgroundColor: palette.popover, borderColor: palette.border }]}
          >
            <Text style={[styles.codePath, { color: palette.frost }]} numberOfLines={1}>
              {where(loc)}
            </Text>
            {excerptLines.length > 0 ? (
              <ScrollView horizontal showsHorizontalScrollIndicator>
                <Text style={[styles.codeText, { color: palette.foreground }]} selectable>
                  {excerptLines.map((l) => `${l.n !== null ? `${l.n}: ` : ""}${l.text}`).join("\n")}
                </Text>
              </ScrollView>
            ) : null}
          </View>
        );
      })}

      <ChipRow>
        {QUICKS.map((q) => (
          <Chip
            key={q.quick}
            label={q.label}
            active={false}
            onPress={() => onRespond(q.quick, "")}
          />
        ))}
        <Chip label={replyOpen ? "Hide note" : "Comment"} active={replyOpen} onPress={() => setReplyOpen((v) => !v)} />
      </ChipRow>

      {replyOpen ? (
        <View style={{ gap: 8 }}>
          <TextInputField
            value={replyText}
            onChangeText={setReplyText}
            placeholder="Write a note to the agent…"
            multiline
          />
          <Button
            label="Send response"
            disabled={!replyText.trim() || busy}
            loading={busy}
            onPress={() => {
              onRespond(QuickResponse.UNSPECIFIED, replyText);
              setReplyText("");
              setReplyOpen(false);
            }}
          />
        </View>
      ) : null}
    </Card>
  );
}

export default function ReviewDetailScreen() {
  const { palette } = useTheme();
  const { controllerUrl } = useMobileSession();
  const { id } = useLocalSearchParams<{ id: string }>();
  const numId = Number(id);
  const vm = useReviewDetailViewModel(numId);

  return (
    <>
      <Stack.Screen options={{ title: `Review #${id}` }} />
      <ScrollView
        style={{ flex: 1, backgroundColor: palette.background }}
        contentContainerStyle={styles.scroll}
        refreshControl={
          <RefreshControl refreshing={vm.query.isRefetching} onRefresh={() => void vm.refetch()} tintColor={palette.primary} />
        }
      >
        {vm.query.isError ? <ErrorBanner error={vm.query.error} /> : null}
        {vm.query.isPending && !vm.review ? (
          <LoadingView label={`Loading review #${id}…`} />
        ) : !vm.review ? (
          <EmptyState message={`Review #${id} was not found.`} />
        ) : (
          <>
            <Card style={{ gap: 8 }}>
              <View style={styles.rowWrap}>
                <Badge label={REVIEW_STATE_LABEL[vm.review.state] ?? "review"} tone="ember" />
                {vm.review.project ? <Badge label={vm.review.project} tone="muted" /> : null}
              </View>
              <Text style={[styles.reviewTitle, { color: palette.foreground }]}>{vm.review.title}</Text>
              <KeyValueRow label="Version" value={versionLine(vm.review)} mono />
              {vm.review.repo ? <KeyValueRow label="Repo" value={remoteName(vm.review.repo)} mono /> : null}
              {vm.review.branch ? <KeyValueRow label="Branch" value={vm.review.branch} mono /> : null}
              {vm.review.implementer?.session ? (
                <KeyValueRow label="Session" value={vm.review.implementer.session} mono />
              ) : null}
              {!ended(vm.review.state) ? (
                <Button
                  label="Close review"
                  variant="secondary"
                  loading={vm.close.isPending}
                  onPress={() => vm.close.mutate()}
                />
              ) : null}
              {vm.respond.isError ? <ErrorBanner error={vm.respond.error} /> : null}
            </Card>

            {vm.groups.length === 0 ? (
              <EmptyState message="No findings reported yet." />
            ) : (
              vm.groups.map((g) => {
                const sev = SEVERITIES.find((s) => s.severity === g.severity);
                return (
                  <View key={g.severity} style={{ gap: 10 }}>
                    <SectionHeader
                      title={`${sev?.label ?? "Findings"} (${g.findings.length})`}
                      subtitle={sev?.hint}
                      right={<Badge label={sev?.label ?? ""} tone={severityTone(g.severity)} />}
                    />
                    {g.findings.map((f) => {
                      const replies = thread(vm.review!.events, f.id);
                      return (
                        <View key={f.id} style={{ gap: 6 }}>
                          <FindingCard
                            finding={f}
                            busy={vm.respond.isPending}
                            onRespond={(quick, text) =>
                              vm.respond.mutate({ findingId: f.id, quick, text })
                            }
                          />
                          {replies.map((ev, idx) => (
                            <Card key={`${String(ev.seq)}-${idx}`} style={{ marginLeft: 16 }}>
                              <Text style={[styles.mono, { color: palette.faint }]}>
                                {ev.by?.at ? ago(ev.by.at, vm.now) : "—"} · {ev.by?.session || "you"}
                              </Text>
                              <Text style={[styles.bodyText, { color: palette.foreground }]}>
                                {[quickLabel(ev.quick), ev.text].filter(Boolean).join(" — ")}
                              </Text>
                            </Card>
                          ))}
                        </View>
                      );
                    })}
                  </View>
                );
              })
            )}

            <Button
              label="Open in Browser"
              variant="ghost"
              onPress={() =>
                void WebBrowser.openBrowserAsync(formatHotbedUrl({ kind: "review", id: numId }, controllerUrl))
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
    gap: 6,
  },
  reviewTitle: {
    fontSize: 18,
    fontWeight: "700",
    lineHeight: 24,
  },
  findingTitle: {
    fontSize: 15,
    fontWeight: "600",
    lineHeight: 21,
  },
  bodyText: {
    fontSize: 13.5,
    lineHeight: 19.5,
  },
  mono: {
    fontFamily: MONO_FONT,
    fontSize: 11,
  },
  codeBox: {
    borderWidth: 1,
    borderRadius: 10,
    padding: 10,
    gap: 6,
  },
  codePath: {
    fontFamily: MONO_FONT,
    fontSize: 11,
  },
  codeText: {
    fontFamily: MONO_FONT,
    fontSize: 11,
    lineHeight: 16,
  },
});
