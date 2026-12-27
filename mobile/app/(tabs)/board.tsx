import { useState } from "react";
import { FlatList, Modal, Pressable, RefreshControl, StyleSheet, Text, View } from "react-native";
import { SafeAreaView } from "react-native-safe-area-context";
import { useLocalSearchParams, useRouter } from "expo-router";
import { Ionicons } from "@expo/vector-icons";
import {
  ago,
  BoardTaskState,
  DEFAULT_TASKS_TAB,
  TASKS_TABS,
  taskFix,
  taskStateInfo,
  useBoardViewModel,
  useTasksViewModel,
  type TasksTab,
} from "@hotbed/core";
import { ProjectBar } from "../../src/components/ProjectBar";
import {
  Badge,
  Button,
  Card,
  Chip,
  ChipRow,
  EmptyState,
  ErrorBanner,
  LoadingView,
  MONO_FONT,
  SegmentedControl,
  TextInputField,
  type Tone,
} from "../../src/components/ui";
import { useTheme } from "../../src/theme/ThemeProvider";

type BoardView = "threads" | "tasks";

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

export default function BoardTabScreen() {
  const { palette } = useTheme();
  const router = useRouter();
  const params = useLocalSearchParams<{ view?: BoardView; tab?: TasksTab; q?: string; label?: string }>();

  const [view, setView] = useState<BoardView>(params.view === "tasks" ? "tasks" : "threads");
  const [search, setSearch] = useState(params.q ?? "");
  const [taskTab, setTaskTab] = useState<TasksTab>(params.tab ?? DEFAULT_TASKS_TAB);

  const boardVm = useBoardViewModel({ q: search, label: params.label });
  const tasksVm = useTasksViewModel({ tab: taskTab, q: search });

  const [composeOpen, setComposeOpen] = useState(false);
  const [composeAsTask, setComposeAsTask] = useState(false);
  const [composeProject, setComposeProject] = useState("");
  const [composeText, setComposeText] = useState("");
  const [composeLabels, setComposeLabels] = useState("");
  const [refreshing, setRefreshing] = useState(false);

  const effectiveProject = boardVm.selectedProject ?? (composeProject || boardVm.projects[0]?.name || "");

  const onRefresh = async () => {
    setRefreshing(true);
    try {
      await (view === "threads" ? boardVm.refetch() : tasksVm.refetch());
    } finally {
      setRefreshing(false);
    }
  };

  const submitCompose = () => {
    if (!effectiveProject || !composeText.trim()) return;
    boardVm.post.mutate(
      {
        project: effectiveProject,
        text: composeText.trim(),
        labels: composeLabels,
        asTask: composeAsTask,
      },
      {
        onSuccess: () => {
          setComposeText("");
          setComposeLabels("");
          setComposeOpen(false);
        },
      },
    );
  };

  return (
    <SafeAreaView style={[styles.root, { backgroundColor: palette.background }]} edges={["top"]}>
      <ProjectBar title="Board" />

      <View style={styles.controls}>
        <View style={styles.topRow}>
          <View style={{ flex: 1 }}>
            <SegmentedControl
              value={view}
              onChange={setView}
              items={[
                { value: "threads", label: "Threads", badge: boardVm.threads.length },
                { value: "tasks", label: "Tasks", badge: tasksVm.tasks.length },
              ]}
            />
          </View>
          <Pressable
            onPress={() => {
              setComposeAsTask(view === "tasks");
              setComposeOpen(true);
            }}
            style={[styles.newBtn, { backgroundColor: palette.primary }]}
          >
            <Ionicons name="add" size={20} color={palette.primaryForeground} />
          </Pressable>
        </View>

        <TextInputField
          value={search}
          onChangeText={setSearch}
          placeholder={view === "threads" ? "Search threads…" : "Search tasks, labels, claimant…"}
          clearButtonMode="while-editing"
          autoCapitalize="none"
          autoCorrect={false}
        />

        {view === "tasks" ? (
          <ChipRow>
            {TASKS_TABS.map((t) => (
              <Chip key={t.tab} label={t.label} active={taskTab === t.tab} onPress={() => setTaskTab(t.tab)} />
            ))}
          </ChipRow>
        ) : null}
      </View>

      {view === "threads" ? (
        boardVm.query.isPending && boardVm.threads.length === 0 ? (
          <LoadingView label="Loading threads…" />
        ) : (
          <FlatList
            data={boardVm.threads}
            keyExtractor={(item) => String(item.message?.id ?? Math.random())}
            contentContainerStyle={styles.list}
            refreshControl={<RefreshControl refreshing={refreshing} onRefresh={onRefresh} tintColor={palette.primary} />}
            ListHeaderComponent={boardVm.query.isError ? <ErrorBanner error={boardVm.query.error} /> : undefined}
            ListEmptyComponent={<EmptyState message="No threads yet. Tap + to post one." />}
            renderItem={({ item }) => {
              const m = item.message;
              if (!m) return null;
              const title = m.text.split("\n")[0] || `Thread #${String(m.id)}`;
              const taskMeta = m.task ? taskStateInfo(m.task.state) : null;
              return (
                <Card onPress={() => router.push(`/board/${String(m.id)}`)}>
                  <View style={styles.rowBetween}>
                    <View style={styles.badges}>
                      <Text style={[styles.idText, { color: palette.primary }]}>#{String(m.id)}</Text>
                      {taskMeta ? <Badge label={taskMeta.label} tone={taskTone(taskMeta.tone)} /> : null}
                      {m.project ? <Badge label={m.project} tone="muted" /> : null}
                    </View>
                    <Text style={[styles.metaText, { color: palette.faint }]}>{ago(m.createdAt, boardVm.now)}</Text>
                  </View>
                  <Text style={[styles.cardTitle, { color: palette.foreground }]} numberOfLines={3}>
                    {title}
                  </Text>
                  <View style={styles.rowBetween}>
                    <Text style={[styles.metaText, { color: palette.mutedForeground }]} numberOfLines={1}>
                      {m.author?.handle || m.by?.actor || "unknown"}
                    </Text>
                    <Text style={[styles.metaText, { color: palette.faint }]}>
                      {item.replies} {item.replies === 1 ? "reply" : "replies"}
                    </Text>
                  </View>
                </Card>
              );
            }}
          />
        )
      ) : tasksVm.query.isPending && tasksVm.tasks.length === 0 ? (
        <LoadingView label="Loading tasks…" />
      ) : (
        <FlatList
          data={tasksVm.tasks}
          keyExtractor={(item) => String(item.message?.id ?? Math.random())}
          contentContainerStyle={styles.list}
          refreshControl={<RefreshControl refreshing={refreshing} onRefresh={onRefresh} tintColor={palette.primary} />}
          ListHeaderComponent={tasksVm.query.isError ? <ErrorBanner error={tasksVm.query.error} /> : undefined}
          ListEmptyComponent={<EmptyState message={`No ${taskTab === "all" ? "" : `${taskTab} `}tasks.`} />}
          renderItem={({ item }) => {
            const m = item.message;
            if (!m || !m.task) return null;
            const t = m.task;
            const meta = taskStateInfo(t.state);
            const fix = taskFix(m);
            const title = m.text.split("\n")[0] || `Task #${String(m.id)}`;
            return (
              <Card onPress={() => router.push(`/board/${String(m.id)}`)}>
                <View style={styles.rowBetween}>
                  <View style={styles.badges}>
                    <Text style={[styles.idText, { color: palette.primary }]}>#{String(m.id)}</Text>
                    <Badge label={meta.label} tone={taskTone(meta.tone)} />
                    {m.project ? <Badge label={m.project} tone="muted" /> : null}
                  </View>
                  <Text style={[styles.metaText, { color: palette.faint }]}>{ago(m.createdAt, tasksVm.now)}</Text>
                </View>
                <Text style={[styles.cardTitle, { color: palette.foreground }]} numberOfLines={3}>
                  {title}
                </Text>
                {fix || t.claim?.actor || t.forActor || t.reason ? (
                  <Text style={[styles.metaText, { color: palette.mutedForeground }]} numberOfLines={2}>
                    {[
                      fix ? `${fix.label}: ${fix.name}` : "",
                      t.claim?.actor ? `claimed by ${t.claim.actor}` : "",
                      t.forActor ? `for ${t.forActor}` : "",
                      t.reason ? t.reason : "",
                    ]
                      .filter(Boolean)
                      .join(" · ")}
                  </Text>
                ) : null}
                {(t.state === BoardTaskState.BLOCKED || tasksVm.canReopen(t.state)) ? (
                  <View style={styles.inlineActions}>
                    {t.state === BoardTaskState.BLOCKED ? (
                      <Button
                        label="Unblock"
                        variant="secondary"
                        onPress={() => tasksVm.unblock.mutate(m.id)}
                        loading={tasksVm.unblock.isPending}
                      />
                    ) : null}
                    {tasksVm.canReopen(t.state) ? (
                      <Button
                        label="Reopen"
                        variant="secondary"
                        onPress={() => tasksVm.reopen.mutate(m.id)}
                        loading={tasksVm.reopen.isPending}
                      />
                    ) : null}
                  </View>
                ) : null}
              </Card>
            );
          }}
        />
      )}

      <Modal visible={composeOpen} animationType="slide" presentationStyle="pageSheet" onRequestClose={() => setComposeOpen(false)}>
        <SafeAreaView style={[styles.root, { backgroundColor: palette.background }]}>
          <View style={[styles.modalHeader, { borderBottomColor: palette.border }]}>
            <Pressable onPress={() => setComposeOpen(false)}>
              <Text style={{ color: palette.mutedForeground, fontSize: 15 }}>Cancel</Text>
            </Pressable>
            <Text style={[styles.modalTitle, { color: palette.foreground }]}>
              {composeAsTask ? "New Task" : "New Thread"}
            </Text>
            <View style={{ width: 52 }} />
          </View>
          <View style={{ padding: 16, gap: 14 }}>
            <SegmentedControl
              value={composeAsTask ? "task" : "thread"}
              onChange={(v) => setComposeAsTask(v === "task")}
              items={[
                { value: "thread", label: "Thread" },
                { value: "task", label: "Task" },
              ]}
            />
            {!boardVm.selectedProject && boardVm.projects.length > 0 ? (
              <ChipRow>
                {boardVm.projects.map((p) => (
                  <Chip
                    key={p.name}
                    label={p.name}
                    active={effectiveProject === p.name}
                    onPress={() => setComposeProject(p.name)}
                  />
                ))}
              </ChipRow>
            ) : null}
            <TextInputField
              label="Message"
              value={composeText}
              onChangeText={setComposeText}
              placeholder={composeAsTask ? "Describe the task…" : "Write a thread update…"}
              multiline
            />
            <TextInputField
              label="Labels (optional)"
              value={composeLabels}
              onChangeText={setComposeLabels}
              placeholder="area=mobile priority=p1"
              autoCapitalize="none"
            />
            {boardVm.post.isError ? <ErrorBanner error={boardVm.post.error} /> : null}
            <Button
              label={composeAsTask ? "Create Task" : "Post Thread"}
              disabled={!effectiveProject || !composeText.trim()}
              loading={boardVm.post.isPending}
              onPress={submitCompose}
            />
          </View>
        </SafeAreaView>
      </Modal>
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
    gap: 8,
  },
  topRow: {
    flexDirection: "row",
    alignItems: "center",
    gap: 8,
  },
  newBtn: {
    width: 38,
    height: 38,
    borderRadius: 10,
    alignItems: "center",
    justifyContent: "center",
  },
  list: {
    padding: 16,
    paddingTop: 8,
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
  idText: {
    fontFamily: MONO_FONT,
    fontSize: 12,
    fontWeight: "700",
  },
  cardTitle: {
    fontSize: 14.5,
    fontWeight: "600",
    lineHeight: 20,
  },
  metaText: {
    fontFamily: MONO_FONT,
    fontSize: 11,
  },
  inlineActions: {
    flexDirection: "row",
    gap: 8,
    marginTop: 4,
  },
  modalHeader: {
    flexDirection: "row",
    alignItems: "center",
    justifyContent: "space-between",
    paddingHorizontal: 16,
    paddingVertical: 14,
    borderBottomWidth: 1,
  },
  modalTitle: {
    fontSize: 16,
    fontWeight: "700",
  },
});
