import { useState } from "react";
import { View } from "react-native";
import { Stack } from "expo-router";
import { StatusBar } from "expo-status-bar";
import { SafeAreaProvider } from "react-native-safe-area-context";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { ProjectProvider } from "@hotbed/core";
import { MobileSessionProvider, useMobileSession } from "../src/auth/SessionProvider";
import { SignInScreen } from "../src/components/SignInScreen";
import { LoadingView } from "../src/components/ui";
import { ThemeProvider, useTheme } from "../src/theme/ThemeProvider";

function AppShell() {
  const { palette, isDark } = useTheme();
  const { hydrated, isSignedIn } = useMobileSession();

  return (
    <View style={{ flex: 1, backgroundColor: palette.background }}>
      <StatusBar style={isDark ? "light" : "dark"} />
      {!hydrated ? (
        <LoadingView label="Starting Hotbed…" />
      ) : !isSignedIn ? (
        <SignInScreen />
      ) : (
        <ProjectProvider>
          <Stack
            screenOptions={{
              headerStyle: { backgroundColor: palette.background },
              headerTintColor: palette.foreground,
              headerShadowVisible: false,
              contentStyle: { backgroundColor: palette.background },
              headerBackTitle: "Back",
            }}
          >
            <Stack.Screen name="(tabs)" options={{ headerShown: false }} />
            <Stack.Screen name="questions/[id]" options={{ title: "Question" }} />
            <Stack.Screen name="board/[id]" options={{ title: "Thread" }} />
            <Stack.Screen name="commands/[id]" options={{ title: "Command" }} />
            <Stack.Screen name="sessions/[id]" options={{ title: "Session" }} />
            <Stack.Screen name="reviews/[id]" options={{ title: "Review" }} />
            <Stack.Screen name="ci/[id]" options={{ title: "CI Run" }} />
            <Stack.Screen name="nodes/[hostname]" options={{ title: "Node" }} />
            <Stack.Screen name="open-web" options={{ title: "Open in Browser" }} />
          </Stack>
        </ProjectProvider>
      )}
    </View>
  );
}

export default function RootLayout() {
  const [queryClient] = useState(
    () =>
      new QueryClient({
        defaultOptions: {
          queries: {
            staleTime: 500,
            retry: 1,
          },
        },
      }),
  );

  return (
    <SafeAreaProvider>
      <QueryClientProvider client={queryClient}>
        <ThemeProvider>
          <MobileSessionProvider>
            <AppShell />
          </MobileSessionProvider>
        </ThemeProvider>
      </QueryClientProvider>
    </SafeAreaProvider>
  );
}
