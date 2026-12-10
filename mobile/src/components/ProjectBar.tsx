import { useState } from "react";
import { Modal, Pressable, ScrollView, StyleSheet, Text, View } from "react-native";
import { Ionicons } from "@expo/vector-icons";
import { useProject, useSnapshot } from "@hotbed/core";
import { useTheme } from "../theme/ThemeProvider";
import { MONO_FONT } from "./ui";

/**
 * Compact header bar shown at the top of tab screens: shows Hotbed brand mark,
 * live cluster connectivity dot, and a global project-scope selector modal.
 */
export function ProjectBar({ title }: { title: string }) {
  const { palette } = useTheme();
  const [project, chooseProject] = useProject();
  const { data: snapshot, isError } = useSnapshot();
  const [pickerOpen, setPickerOpen] = useState(false);

  const projects = snapshot?.projects ?? [];
  const onlineNodes = snapshot?.nodes.filter((n) => n.online).length ?? 0;

  return (
    <>
      <View style={[styles.bar, { borderBottomColor: palette.border, backgroundColor: palette.background }]}>
        <View style={styles.left}>
          <View
            style={[
              styles.dot,
              { backgroundColor: isError ? palette.critical : onlineNodes > 0 ? palette.primary : palette.faint },
            ]}
          />
          <Text style={[styles.title, { color: palette.foreground }]}>{title}</Text>
        </View>
        <Pressable
          onPress={() => setPickerOpen(true)}
          style={[styles.pill, { backgroundColor: palette.card, borderColor: palette.borderStrong }]}
        >
          <Ionicons name="folder-outline" size={13} color={project ? palette.primary : palette.mutedForeground} />
          <Text style={[styles.pillText, { color: palette.foreground }]} numberOfLines={1}>
            {project ?? "All projects"}
          </Text>
          <Ionicons name="chevron-down" size={13} color={palette.mutedForeground} />
        </Pressable>
      </View>

      <Modal visible={pickerOpen} transparent animationType="fade" onRequestClose={() => setPickerOpen(false)}>
        <Pressable style={styles.backdrop} onPress={() => setPickerOpen(false)}>
          <Pressable
            onPress={() => {}}
            style={[styles.sheet, { backgroundColor: palette.popover, borderColor: palette.borderStrong }]}
          >
            <Text style={[styles.sheetTitle, { color: palette.foreground }]}>Scope to project</Text>
            <ScrollView style={{ maxHeight: 340 }}>
              <Pressable
                onPress={() => {
                  chooseProject(null);
                  setPickerOpen(false);
                }}
                style={[styles.option, project === null && { backgroundColor: palette.emberWash }]}
              >
                <Text style={[styles.optionLabel, { color: palette.foreground }]}>Every project</Text>
                {project === null ? <Ionicons name="checkmark" size={18} color={palette.primary} /> : null}
              </Pressable>
              {projects.map((p) => {
                const selected = project === p.name;
                return (
                  <Pressable
                    key={p.name}
                    onPress={() => {
                      chooseProject(p.name);
                      setPickerOpen(false);
                    }}
                    style={[styles.option, selected && { backgroundColor: palette.emberWash }]}
                  >
                    <Text style={[styles.optionLabel, { color: palette.foreground }]}>{p.name}</Text>
                    {selected ? <Ionicons name="checkmark" size={18} color={palette.primary} /> : null}
                  </Pressable>
                );
              })}
            </ScrollView>
          </Pressable>
        </Pressable>
      </Modal>
    </>
  );
}

const styles = StyleSheet.create({
  bar: {
    flexDirection: "row",
    alignItems: "center",
    justifyContent: "space-between",
    paddingHorizontal: 16,
    paddingVertical: 10,
    borderBottomWidth: 1,
    gap: 12,
  },
  left: {
    flexDirection: "row",
    alignItems: "center",
    gap: 8,
  },
  dot: {
    width: 8,
    height: 8,
    borderRadius: 999,
  },
  title: {
    fontSize: 20,
    fontWeight: "700",
    letterSpacing: -0.3,
  },
  pill: {
    flexDirection: "row",
    alignItems: "center",
    gap: 6,
    paddingHorizontal: 10,
    paddingVertical: 6,
    borderRadius: 999,
    borderWidth: 1,
    maxWidth: 185,
  },
  pillText: {
    fontFamily: MONO_FONT,
    fontSize: 11.5,
  },
  backdrop: {
    flex: 1,
    backgroundColor: "rgba(0, 0, 0, 0.55)",
    justifyContent: "center",
    padding: 24,
  },
  sheet: {
    borderRadius: 16,
    borderWidth: 1,
    padding: 16,
    gap: 10,
  },
  sheetTitle: {
    fontSize: 16,
    fontWeight: "700",
  },
  option: {
    flexDirection: "row",
    alignItems: "center",
    justifyContent: "space-between",
    paddingVertical: 12,
    paddingHorizontal: 12,
    borderRadius: 10,
  },
  optionLabel: {
    fontFamily: MONO_FONT,
    fontSize: 13.5,
  },
});
