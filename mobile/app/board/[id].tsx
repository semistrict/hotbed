import { useState } from "react";
import { KeyboardAvoidingView, Platform, Pressable, RefreshControl, ScrollView, StyleSheet, Text, View } from "react-native";
import { Stack, useLocalSearchParams } from "expo-router";
import * as WebBrowser from "expo-web-browser";
import {
  ago,
  BoardTaskState,
  emojiDisplay,
  formatHotbedUrl,
  QUICK_REACTIONS,
  taskStateInfo,
  useBoardThreadViewModel,
  type BoardMessage,
} from "@hotbed/core";
import { useMobileSession } from "../../src/auth/SessionProvider";
import {
  Badge,
  Button,
  Card,
  EmptyState,
  ErrorBanner,
  LoadingView,
  MONO_FONT,
  SectionHeader,
  TextInputField,
  type Tone,
} from "../../src/components/ui";
import { useTheme } from "../../src/theme/ThemeProvider";

function taskTone(tone: ReturnType<typeof taskStateInfo>["tone"]): Tone {
  switch (tone) {
    case "primary":
      return "ember";
    case "info":
      return "frost";
    case "warning":
      return "warning";
    case "good":
      return "good";
    case "critical":
      return "critical";
    default:
      return "muted";
  }
}

function MessageBubble({
  msg,
  now,
  onReact,
}: {
  msg: BoardMessage;
  now: number;
  onReact: (emoji: string) => void;
}) {
  const { palette } = useTheme();
  const author = msg.author?.handle || msg.by?.actor || "unknown";
  const reactions = msg.reactions ?? [];

  return (
    <Card style={{ gap: 8 }}>
      <View style={styles.msgHeader}>
        <Text style={[styles.author, { color: palette.foreground }]}>{author}</Text>
        <Text style={[styles.mono, { color: palette.faint }]}>{ago(msg.createdAt, now)}</Text>
      </View>
      <Text style={[styles.msgText, { color: palette.foreground }]} selectable>
        {msg.text}
      </Text>
      {Object.keys(msg.labels).length > 0 ? (
        <View style={styles.rowWrap}>
          {Object.entries(msg.labels).map(([k, v]) => (
            <Badge key={k} label={`${k}=${v}`} tone="muted" />
          ))}
        </View>
      ) : null}
      <View style={styles.rowWrap}>
        {reactions.map((r) => (
          <Pressable
            key={r.emoji}
            onPress={() => onReact(r.emoji)}
            style={[styles.reactPill, { backgroundColor: palette.secondary, borderColor: palette.borderStrong }]}
          >
            <Text style={{ fontSize: 12, color: palette.foreground }}>
              {emojiDisplay(r.emoji)} {r.actors.length}
            </Text>
          </Pressable>
        ))}
        {QUICK_REACTIONS.filter((e) => !reactions.some((r) => r.emoji === e)).map((e) => (
          <Pressable
            key={e}
            onPress={() => onReact(e)}
            style={[styles.reactPill, { borderColor: palette.border }]}
          >
            <Text style={{ fontSize: 12, opacity: 0.7 }}>{emojiDisplay(e)}</Text>
          </Pressable>
        ))}
      </View>
    </Card>
  );
}

export default function BoardThreadDetailScreen() {
  const { palette } = useTheme();
  const { controllerUrl } = useMobileSession();
  const { id } = useLocalSearchParams<{ id: string }>();
  const vm = useBoardThreadViewModel(id);
  const [replyText, setReplyText] = useState("");

  const sendReply = () => {
    const trimmed = replyText.trim();
    if (!trimmed) return;
    vm.reply.mutate(
      { text: trimmed },
      {
        onSuccess: () => setReplyText(""),
      },
    );
  };

  const taskMeta = vm.task ? taskStateInfo(vm.task.state) : null;

  return (
    <>
      <Stack.Screen options={{ title: `Thread #${id}` }} />
      <KeyboardAvoidingView
        style={{ flex: 1, backgroundColor: palette.background }}
        behavior={Platform.OS === "ios" ? "padding" : undefined}
        keyboardVerticalOffset={90}
      >
        <ScrollView
          contentContainerStyle={styles.scroll}
          refreshControl={
            <RefreshControl refreshing={vm.query.isRefetching} onRefresh={() => void vm.refetch()} tintColor={palette.primary} />
          }
        >
          {vm.query.isError ? <ErrorBanner error={vm.query.error} /> : null}
          {vm.query.isPending && !vm.root ? (
            <LoadingView label={`Loading thread #${id}…`} />
          ) : !vm.root ? (
            <EmptyState message={`Thread #${id} was not found.`} />
          ) : (
            <>
              {vm.task && taskMeta ? (
                <Card style={{ gap: 8 }}>
                  <View style={styles.msgHeader}>
                    <View style={styles.rowWrap}>
                      <Badge label={`task: ${taskMeta.label}`} tone={taskTone(taskMeta.tone)} />
                      {vm.project ? <Badge label={vm.project} tone="muted" /> : null}
                    </View>
                  </View>
                  {vm.task.claim?.actor ? (
                    <Text style={[styles.mono, { color: palette.mutedForeground }]}>
                      Claimed by {vm.task.claim.actor}
                    </Text>
                  ) : null}
                  {vm.task.reason || vm.task.result ? (
                    <Text style={[styles.msgText, { color: palette.mutedForeground }]}>
                      {vm.task.result || vm.task.reason}
                    </Text>
                  ) : null}
                  <View style={styles.rowWrap}>
                    {vm.task.state === BoardTaskState.BLOCKED ? (
                      <Button
                        label="Unblock"
                        variant="secondary"
                        loading={vm.unblockTask.isPending}
                        onPress={() => vm.unblockTask.mutate()}
                      />
                    ) : null}
                    {(vm.task.state === BoardTaskState.COMPLETED ||
                      vm.task.state === BoardTaskState.FAILED ||
                      vm.task.state === BoardTaskState.CANCELED) ? (
                      <Button
                        label="Reopen"
                        variant="secondary"
                        loading={vm.reopenTask.isPending}
                        onPress={() => vm.reopenTask.mutate()}
                      />
                    ) : null}
                    {(vm.task.state === BoardTaskState.READY || vm.task.state === BoardTaskState.CLAIMED) ? (
                      <>
                        <Button
                          label="Block"
                          variant="ghost"
                          loading={vm.blockTask.isPending}
                          onPress={() => vm.blockTask.mutate("held from mobile")}
                        />
                        <Button
                          label="Cancel task"
                          variant="destructive"
                          loading={vm.cancelTask.isPending}
                          onPress={() => vm.cancelTask.mutate("canceled from mobile")}
                        />
                      </>
                    ) : null}
                  </View>
                </Card>
              ) : !vm.root.deleted ? (
                <Button
                  label="Convert to Task"
                  variant="secondary"
                  loading={vm.convertToTask.isPending}
                  onPress={() => vm.convertToTask.mutate()}
                />
              ) : null}

              <MessageBubble
                msg={vm.root}
                now={vm.now}
                onReact={(emoji) => vm.react.mutate({ id: vm.root!.id, emoji })}
              />

              {vm.replies.length > 0 ? (
                <>
                  <SectionHeader title={`Replies (${vm.replies.length})`} />
                  {vm.replies.map((reply) => (
                    <MessageBubble
                      key={String(reply.id)}
                      msg={reply}
                      now={vm.now}
                      onReact={(emoji) => vm.react.mutate({ id: reply.id, emoji })}
                    />
                  ))}
                </>
              ) : null}

              <SectionHeader title="Reply" />
              <Card style={{ gap: 10 }}>
                <TextInputField
                  value={replyText}
                  onChangeText={setReplyText}
                  placeholder="Write a reply…"
                  multiline
                />
                {vm.reply.isError ? <ErrorBanner error={vm.reply.error} /> : null}
                <Button
                  label="Send reply"
                  disabled={!replyText.trim()}
                  loading={vm.reply.isPending}
                  onPress={sendReply}
                />
              </Card>

              <Button
                label="Open in Browser"
                variant="ghost"
                onPress={() =>
                  void WebBrowser.openBrowserAsync(formatHotbedUrl({ kind: "boardThread", id: String(id) }, controllerUrl))
                }
              />
            </>
          )}
        </ScrollView>
      </KeyboardAvoidingView>
    </>
  );
}

const styles = StyleSheet.create({
  scroll: {
    padding: 16,
    gap: 12,
  },
  msgHeader: {
    flexDirection: "row",
    alignItems: "center",
    justifyContent: "space-between",
    gap: 8,
  },
  author: {
    fontFamily: MONO_FONT,
    fontSize: 12.5,
    fontWeight: "700",
  },
  mono: {
    fontFamily: MONO_FONT,
    fontSize: 11,
  },
  msgText: {
    fontSize: 14,
    lineHeight: 20.5,
  },
  rowWrap: {
    flexDirection: "row",
    flexWrap: "wrap",
    gap: 6,
  },
  reactPill: {
    paddingHorizontal: 8,
    paddingVertical: 4,
    borderRadius: 999,
    borderWidth: 1,
  },
});
