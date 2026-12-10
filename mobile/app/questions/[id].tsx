import { RefreshControl, ScrollView, StyleSheet, Text, View } from "react-native";
import { Stack, useLocalSearchParams } from "expo-router";
import * as WebBrowser from "expo-web-browser";
import { ago, formatHotbedUrl, useQuestionDetailViewModel } from "@hotbed/core";
import { useMobileSession } from "../../src/auth/SessionProvider";
import { QuestionCard } from "../../src/components/QuestionCard";
import { Button, Card, EmptyState, ErrorBanner, LoadingView, MONO_FONT, SectionHeader } from "../../src/components/ui";
import { useTheme } from "../../src/theme/ThemeProvider";

export default function QuestionDetailScreen() {
  const { palette } = useTheme();
  const { controllerUrl } = useMobileSession();
  const { id } = useLocalSearchParams<{ id: string }>();
  const numId = Number(id);
  const vm = useQuestionDetailViewModel(numId);

  return (
    <>
      <Stack.Screen options={{ title: `Question #${id}` }} />
      <ScrollView
        style={{ flex: 1, backgroundColor: palette.background }}
        contentContainerStyle={styles.scroll}
        refreshControl={
          <RefreshControl refreshing={vm.query.isRefetching} onRefresh={() => void vm.refetch()} tintColor={palette.primary} />
        }
      >
        {vm.query.isError ? <ErrorBanner error={vm.query.error} /> : null}
        {vm.query.isPending && !vm.question ? (
          <LoadingView label={`Loading question #${id}…`} />
        ) : !vm.question ? (
          <EmptyState message={`Question #${id} was not found.`} />
        ) : (
          <>
            <QuestionCard question={vm.question} now={vm.now} />

            {vm.history.length > 0 ? (
              <>
                <SectionHeader title={`History (${vm.history.length})`} />
                <Card style={{ gap: 8 }}>
                  {vm.history.map((ev, idx) => (
                    <View key={`${String(ev.seq)}-${idx}`} style={styles.histRow}>
                      <Text style={[styles.mono, { color: palette.faint }]}>
                        {ev.by?.at ? ago(ev.by.at, vm.now) : "—"}
                      </Text>
                      <Text style={[styles.histText, { color: palette.foreground }]}>
                        {ev.what}
                        {ev.by?.session ? ` · ${ev.by.session}` : ""}
                        {ev.by?.reason ? ` — ${ev.by.reason}` : ""}
                      </Text>
                    </View>
                  ))}
                </Card>
              </>
            ) : null}

            <Button
              label="Open in Browser"
              variant="ghost"
              onPress={() =>
                void WebBrowser.openBrowserAsync(formatHotbedUrl({ kind: "question", id: numId }, controllerUrl))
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
  histRow: {
    flexDirection: "row",
    gap: 10,
    alignItems: "flex-start",
  },
  mono: {
    fontFamily: MONO_FONT,
    fontSize: 11,
    minWidth: 56,
  },
  histText: {
    flex: 1,
    fontSize: 12.5,
    lineHeight: 18,
  },
});
