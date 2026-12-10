import { StyleSheet, Text, View } from "react-native";
import { Stack, useLocalSearchParams, useRouter } from "expo-router";
import * as WebBrowser from "expo-web-browser";
import { useMobileSession } from "../src/auth/SessionProvider";
import { Button, Card, MONO_FONT } from "../src/components/ui";
import { isWeb, navigateWeb, withDesktopUiParam } from "../src/platform";
import { useTheme } from "../src/theme/ThemeProvider";

/**
 * Fallback screen for iOS Universal Links pointing to desktop-only cockpit
 * pages (e.g. /admin-explorer, /settings, /docs, /workspaces/:id).
 */
export default function OpenWebScreen() {
  const { palette } = useTheme();
  const { controllerUrl } = useMobileSession();
  const router = useRouter();
  const { url, path } = useLocalSearchParams<{ url?: string; path?: string }>();
  const rawTarget = url || `${controllerUrl}${path || ""}`;
  const targetUrl = withDesktopUiParam(rawTarget);

  return (
    <>
      <Stack.Screen options={{ title: "Open in Browser" }} />
      <View style={[styles.root, { backgroundColor: palette.background }]}>
        <Card style={{ gap: 12 }}>
          <Text style={[styles.heading, { color: palette.foreground }]}>Web cockpit view</Text>
          <Text style={[styles.desc, { color: palette.mutedForeground }]}>
            This route is available in the full web cockpit. Open it in your browser or head back to the app.
          </Text>
          <Text style={[styles.urlText, { color: palette.frost }]} selectable>
            {targetUrl}
          </Text>
          <Button
            label={isWeb ? "Open Desktop View" : "Open in Browser"}
            onPress={() => {
              if (isWeb) {
                navigateWeb(targetUrl);
              } else {
                void WebBrowser.openBrowserAsync(targetUrl);
              }
            }}
          />
          <Button label="Back to Questions" variant="ghost" onPress={() => router.replace("/(tabs)/questions")} />
        </Card>
      </View>
    </>
  );
}

const styles = StyleSheet.create({
  root: {
    flex: 1,
    justifyContent: "center",
    padding: 20,
  },
  heading: {
    fontSize: 20,
    fontWeight: "700",
  },
  desc: {
    fontSize: 14,
    lineHeight: 20,
  },
  urlText: {
    fontFamily: MONO_FONT,
    fontSize: 12,
  },
});
