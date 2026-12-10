import { Pressable, StyleSheet, Text, View } from "react-native";
import { Ionicons } from "@expo/vector-icons";
import {
  ago,
  QuestionState,
  remoteName,
  responseLine,
  useQuestionActions,
  type Question,
} from "@hotbed/core";
import { useTheme } from "../theme/ThemeProvider";
import { Badge, Button, Card, ErrorBanner, MONO_FONT, TextInputField, type Tone } from "./ui";

function questionStateMeta(state: QuestionState): { label: string; tone: Tone } {
  switch (state) {
    case QuestionState.OPEN:
      return { label: "open", tone: "ember" };
    case QuestionState.ANSWERED:
      return { label: "answered", tone: "frost" };
    case QuestionState.DISMISSED:
      return { label: "dismissed", tone: "muted" };
    case QuestionState.HANDLED:
      return { label: "handled", tone: "good" };
    case QuestionState.DELETED:
      return { label: "deleted", tone: "critical" };
    default:
      return { label: "unknown", tone: "muted" };
  }
}

export function QuestionCard({
  question,
  now,
  onOpenDetail,
  compact = false,
}: {
  question: Question;
  now: number;
  onOpenDetail?: () => void;
  compact?: boolean;
}) {
  const { palette } = useTheme();
  const vm = useQuestionActions(question);
  const st = questionStateMeta(question.state);
  const answerSummary = responseLine(question);
  const prompt = question.prompt;
  const options = prompt?.options ?? [];
  const multiSelect = Boolean(prompt?.multiSelect);
  const askedAt = question.asked?.at ?? question.updatedAt;

  return (
    <Card style={{ gap: 10 }}>
      <Pressable onPress={onOpenDetail} disabled={!onOpenDetail} style={styles.headerRow}>
        <View style={styles.badges}>
          <Text style={[styles.idText, { color: palette.primary }]}>#{question.id}</Text>
          <Badge label={st.label} tone={st.tone} />
          {prompt?.header ? <Badge label={prompt.header} tone="muted" /> : null}
          {question.project ? <Badge label={question.project} tone="muted" /> : null}
          {multiSelect ? <Badge label="multi" tone="muted" /> : null}
        </View>
        <View style={styles.metaRight}>
          <Text style={[styles.timeText, { color: palette.faint }]}>{ago(askedAt, now)}</Text>
          {onOpenDetail ? <Ionicons name="chevron-forward" size={14} color={palette.faint} /> : null}
        </View>
      </Pressable>

      <Pressable onPress={onOpenDetail} disabled={!onOpenDetail} style={{ gap: 6 }}>
        <Text style={[styles.prompt, { color: palette.foreground }]} numberOfLines={compact ? 5 : undefined}>
          {prompt?.question || `Question #${question.id}`}
        </Text>
        {prompt?.body ? (
          <Text style={[styles.context, { color: palette.mutedForeground }]} numberOfLines={compact ? 4 : undefined}>
            {prompt.body}
          </Text>
        ) : null}
        {question.asked?.session || question.repo ? (
          <Text style={[styles.fromLine, { color: palette.faint }]} numberOfLines={1}>
            {[
              question.asked?.session ? `session ${question.asked.session}` : "",
              question.repo ? remoteName(question.repo) : "",
            ]
              .filter(Boolean)
              .join(" · ")}
          </Text>
        ) : null}
      </Pressable>

      {answerSummary && !vm.editingAnswer ? (
        <View style={[styles.answerBox, { backgroundColor: palette.secondary, borderColor: palette.borderStrong }]}>
          <Text style={[styles.answerLabel, { color: palette.mutedForeground }]}>Response</Text>
          <Text style={[styles.answerText, { color: palette.foreground }]}>{answerSummary}</Text>
          {question.answer?.notes ? (
            <Text style={[styles.notesText, { color: palette.mutedForeground }]}>{question.answer.notes}</Text>
          ) : null}
        </View>
      ) : null}

      {vm.canAnswer ? (
        <View style={{ gap: 8 }}>
          {options.map((opt) => {
            const selected = vm.draft.picked.includes(opt.label);
            return (
              <Pressable
                key={opt.label}
                disabled={vm.busy}
                onPress={() => vm.pickOption(opt.label)}
                style={({ pressed }) => [
                  styles.optionRow,
                  {
                    backgroundColor: selected ? palette.emberWash : palette.background,
                    borderColor: selected ? palette.primary : palette.borderStrong,
                  },
                  pressed && { opacity: 0.8 },
                ]}
              >
                <View style={styles.optionTop}>
                  <Ionicons
                    name={
                      multiSelect
                        ? selected
                          ? "checkbox"
                          : "square-outline"
                        : selected
                          ? "radio-button-on"
                          : "radio-button-off"
                    }
                    size={18}
                    color={selected ? palette.primary : palette.mutedForeground}
                  />
                  <Text style={[styles.optionLabel, { color: palette.foreground }]}>{opt.label}</Text>
                  {opt.implemented ? <Badge label="implemented" tone="good" /> : null}
                  {opt.recommended ? <Badge label="recommended" tone="ember" /> : null}
                </View>
                {opt.description ? (
                  <Text style={[styles.optionDesc, { color: palette.mutedForeground }]}>{opt.description}</Text>
                ) : null}
              </Pressable>
            );
          })}

          <Pressable
            disabled={vm.busy}
            onPress={vm.toggleOwnWords}
            style={[
              styles.optionRow,
              {
                backgroundColor: vm.draft.ownWords ? palette.emberWash : palette.background,
                borderColor: vm.draft.ownWords ? palette.primary : palette.border,
              },
            ]}
          >
            <View style={styles.optionTop}>
              <Ionicons
                name={vm.draft.ownWords ? "create" : "create-outline"}
                size={17}
                color={vm.draft.ownWords ? palette.primary : palette.mutedForeground}
              />
              <Text style={[styles.optionLabel, { color: palette.foreground }]}>Answer in your own words</Text>
            </View>
          </Pressable>

          {vm.draft.ownWords ? (
            <TextInputField
              value={vm.draft.other}
              onChangeText={(other) => vm.setDraft((d) => ({ ...d, other }))}
              placeholder="Write your answer…"
              multiline
            />
          ) : null}

          {(multiSelect || vm.draft.ownWords || vm.editingAnswer) ? (
            <>
              <TextInputField
                value={vm.draft.notes}
                onChangeText={(notes) => vm.setDraft((d) => ({ ...d, notes }))}
                placeholder="Optional note for the agent…"
              />
              <View style={styles.actionRow}>
                <Button
                  label={vm.editingAnswer ? "Update answer" : "Send answer"}
                  disabled={!vm.ready}
                  loading={vm.answer.isPending}
                  onPress={vm.submitDraft}
                  style={{ flex: 1 }}
                />
                {vm.editingAnswer ? (
                  <Button label="Cancel" variant="ghost" onPress={vm.cancelEditingAnswer} />
                ) : null}
              </View>
            </>
          ) : null}
        </View>
      ) : null}

      {vm.dismissOpen ? (
        <View style={{ gap: 8 }}>
          <TextInputField
            value={vm.dismissReason}
            onChangeText={vm.setDismissReason}
            placeholder="Optional reason for dismissing…"
          />
          <View style={styles.actionRow}>
            <Button
              label="Confirm dismiss"
              variant="destructive"
              loading={vm.dismiss.isPending}
              onPress={() => vm.dismiss.mutate(vm.dismissReason)}
              style={{ flex: 1 }}
            />
            <Button label="Cancel" variant="ghost" onPress={() => vm.setDismissOpen(false)} />
          </View>
        </View>
      ) : null}

      <View style={styles.footerActions}>
        {vm.canDismiss && !vm.dismissOpen ? (
          <Button label="Dismiss" variant="ghost" disabled={vm.busy} onPress={() => vm.setDismissOpen(true)} />
        ) : null}
        {question.state === QuestionState.ANSWERED && !vm.editingAnswer ? (
          <Button label="Change answer" variant="secondary" disabled={vm.busy} onPress={vm.startEditingAnswer} />
        ) : null}
        {vm.canReopen ? (
          <Button
            label="Reopen"
            variant="ghost"
            loading={vm.reopen.isPending}
            onPress={() => vm.reopen.mutate()}
          />
        ) : null}
      </View>

      {vm.error ? <ErrorBanner error={vm.error} /> : null}
    </Card>
  );
}

const styles = StyleSheet.create({
  headerRow: {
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
    fontSize: 12.5,
    fontWeight: "700",
  },
  metaRight: {
    flexDirection: "row",
    alignItems: "center",
    gap: 4,
  },
  timeText: {
    fontFamily: MONO_FONT,
    fontSize: 11,
  },
  prompt: {
    fontSize: 15.5,
    fontWeight: "600",
    lineHeight: 22,
  },
  context: {
    fontSize: 13.5,
    lineHeight: 19.5,
  },
  fromLine: {
    fontFamily: MONO_FONT,
    fontSize: 11,
  },
  answerBox: {
    borderRadius: 10,
    borderWidth: 1,
    padding: 10,
    gap: 4,
  },
  answerLabel: {
    fontFamily: MONO_FONT,
    fontSize: 10,
    textTransform: "uppercase",
    letterSpacing: 1,
  },
  answerText: {
    fontSize: 14,
    fontWeight: "600",
    lineHeight: 20,
  },
  notesText: {
    fontSize: 12.5,
    lineHeight: 18,
  },
  optionRow: {
    borderWidth: 1,
    borderRadius: 11,
    padding: 11,
    gap: 4,
  },
  optionTop: {
    flexDirection: "row",
    alignItems: "center",
    gap: 8,
  },
  optionLabel: {
    flex: 1,
    fontSize: 14,
    fontWeight: "600",
  },
  optionDesc: {
    fontSize: 12.5,
    lineHeight: 18,
    paddingLeft: 26,
  },
  actionRow: {
    flexDirection: "row",
    gap: 8,
  },
  footerActions: {
    flexDirection: "row",
    flexWrap: "wrap",
    gap: 8,
  },
});
