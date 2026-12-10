import { useState } from "react";
import { FlatList, RefreshControl, StyleSheet, View } from "react-native";
import { SafeAreaView } from "react-native-safe-area-context";
import { useLocalSearchParams, useRouter } from "expo-router";
import {
  QUESTION_TABS,
  useQuestionsViewModel,
  type QuestionOrderSlug,
  type QuestionTab,
} from "@hotbed/core";
import { ProjectBar } from "../../src/components/ProjectBar";
import { QuestionCard } from "../../src/components/QuestionCard";
import { Chip, ChipRow, EmptyState, ErrorBanner, LoadingView } from "../../src/components/ui";
import { useTheme } from "../../src/theme/ThemeProvider";

export default function QuestionsTabScreen() {
  const { palette } = useTheme();
  const router = useRouter();
  const params = useLocalSearchParams<{ tab?: QuestionTab; sort?: QuestionOrderSlug }>();

  const [tab, setTab] = useState<QuestionTab>(params.tab ?? "inbox");
  const [sort, setSort] = useState<QuestionOrderSlug | undefined>(params.sort);

  const vm = useQuestionsViewModel({ tab, sort });
  const [refreshing, setRefreshing] = useState(false);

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
      <ProjectBar title="Questions" />
      <View style={styles.controls}>
        <ChipRow>
          {QUESTION_TABS.map((t) => (
            <Chip
              key={t.tab}
              label={t.label}
              count={vm.counts[t.tab]}
              active={vm.tab === t.tab}
              onPress={() => {
                setTab(t.tab);
                setSort(undefined);
              }}
            />
          ))}
        </ChipRow>
        <ChipRow>
          {vm.availableSorts.map((o) => (
            <Chip
              key={o.sort}
              label={`sort: ${o.label}`}
              active={vm.sort === o.sort}
              onPress={() => setSort(o.sort)}
            />
          ))}
        </ChipRow>
      </View>

      {vm.list.isError ? (
        <View style={{ paddingHorizontal: 16 }}>
          <ErrorBanner error={vm.list.error} />
        </View>
      ) : null}

      {!vm.snapshot && vm.list.isPending ? (
        <LoadingView label="Loading questions…" />
      ) : (
        <FlatList
          data={vm.questions}
          keyExtractor={(item) => String(item.id)}
          contentContainerStyle={styles.list}
          refreshControl={<RefreshControl refreshing={refreshing} onRefresh={onRefresh} tintColor={palette.primary} />}
          ListEmptyComponent={!vm.list.isPlaceholderData ? <EmptyState message={vm.emptyMessage} /> : undefined}
          renderItem={({ item }) => (
            <QuestionCard
              question={item}
              now={vm.now}
              compact
              onOpenDetail={() => router.push(`/questions/${item.id}`)}
            />
          )}
        />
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
    gap: 6,
  },
  list: {
    padding: 16,
    paddingTop: 8,
    gap: 12,
  },
});
