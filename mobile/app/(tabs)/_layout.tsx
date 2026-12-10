import { Tabs } from "expo-router";
import { Ionicons } from "@expo/vector-icons";
import { isLive, useScopedSnapshot } from "@hotbed/core";
import { useTheme } from "../../src/theme/ThemeProvider";

export default function TabsLayout() {
  const { palette } = useTheme();
  const { data: s } = useScopedSnapshot();
  const openQuestions = s?.openQuestions ?? 0;
  const liveCommands = s ? s.commands.filter(isLive).length : 0;

  const iconColor = (c: unknown) => (typeof c === "string" ? c : palette.mutedForeground);

  return (
    <Tabs
      screenOptions={{
        headerShown: false,
        tabBarStyle: {
          backgroundColor: palette.card,
          borderTopColor: palette.border,
        },
        tabBarActiveTintColor: palette.primary,
        tabBarInactiveTintColor: palette.mutedForeground,
        tabBarBadgeStyle: {
          backgroundColor: palette.primary,
          color: palette.primaryForeground,
          fontSize: 10,
          fontWeight: "700",
        },
      }}
    >
      <Tabs.Screen
        name="questions"
        options={{
          title: "Questions",
          tabBarBadge: openQuestions > 0 ? openQuestions : undefined,
          tabBarIcon: ({ color, size }) => <Ionicons name="help-circle-outline" size={size} color={iconColor(color)} />,
        }}
      />
      <Tabs.Screen
        name="board"
        options={{
          title: "Board",
          tabBarIcon: ({ color, size }) => <Ionicons name="chatbubbles-outline" size={size} color={iconColor(color)} />,
        }}
      />
      <Tabs.Screen
        name="runs"
        options={{
          title: "Work",
          tabBarBadge: liveCommands > 0 ? liveCommands : undefined,
          tabBarIcon: ({ color, size }) => <Ionicons name="terminal-outline" size={size} color={iconColor(color)} />,
        }}
      />
      <Tabs.Screen
        name="fleet"
        options={{
          title: "Fleet",
          tabBarIcon: ({ color, size }) => <Ionicons name="server-outline" size={size} color={iconColor(color)} />,
        }}
      />
      <Tabs.Screen
        name="account"
        options={{
          title: "Account",
          tabBarIcon: ({ color, size }) => <Ionicons name="person-circle-outline" size={size} color={iconColor(color)} />,
        }}
      />
    </Tabs>
  );
}
