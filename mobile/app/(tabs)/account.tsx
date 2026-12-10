import { ScrollView, StyleSheet, Text, View } from "react-native";
import { SafeAreaView } from "react-native-safe-area-context";
import * as WebBrowser from "expo-web-browser";
import {
  useAuthMe,
  useProject,
  useSnapshot,
  useSwitchOrganization,
  type ThemeMode,
} from "@hotbed/core";
import { useMobileSession } from "../../src/auth/SessionProvider";
import { ProjectBar } from "../../src/components/ProjectBar";
import {
  Badge,
  Button,
  Card,
  Chip,
  ChipRow,
  ErrorBanner,
  KeyValueRow,
  SectionHeader,
  SegmentedControl,
} from "../../src/components/ui";
import { confirmAction, isWeb, navigateWeb, withDesktopUiParam } from "../../src/platform";
import { useTheme } from "../../src/theme/ThemeProvider";

export default function AccountTabScreen() {
  const { palette, mode, setMode } = useTheme();
  const { controllerUrl, signOut } = useMobileSession();
  const auth = useAuthMe();
  const switchOrg = useSwitchOrganization();
  const [project, chooseProject] = useProject();
  const { data: snapshot } = useSnapshot();

  const confirmSignOut = () => {
    confirmAction(
      "Sign out of Hotbed?",
      "Your session token will be removed from this device.",
      "Sign out",
      () => void signOut(),
    );
  };

  return (
    <SafeAreaView style={[styles.root, { backgroundColor: palette.background }]} edges={["top"]}>
      <ProjectBar title="Account" />

      <ScrollView contentContainerStyle={styles.scroll}>
        <SectionHeader title="Connection" />
        <Card style={{ gap: 10 }}>
          <KeyValueRow label="Controller" value={controllerUrl} mono />
          <KeyValueRow label="User" value={auth.data?.user.login || auth.data?.user.name || "—"} mono />
          <KeyValueRow label="Auth" value={auth.data?.authMethod || "token"} mono />
          {auth.data?.organization ? (
            <View style={styles.orgRow}>
              <Text style={[styles.orgLabel, { color: palette.mutedForeground }]}>Organization</Text>
              <View style={{ flexDirection: "row", alignItems: "center", gap: 6 }}>
                <Text style={{ color: palette.foreground, fontWeight: "600" }}>{auth.data.organization.name}</Text>
                <Badge label={auth.data.organization.role} tone="ember" />
              </View>
            </View>
          ) : null}
        </Card>

        {auth.data?.orgsEnabled && auth.data.organizations.length > 1 ? (
          <>
            <SectionHeader title="Switch organization" />
            <Card style={{ gap: 8 }}>
              <ChipRow>
                {auth.data.organizations.map((org) => (
                  <Chip
                    key={org.id}
                    label={`${org.name} (${org.role})`}
                    active={auth.data?.organization?.id === org.id}
                    onPress={() => {
                      if (auth.data?.organization?.id !== org.id) {
                        switchOrg.mutate(org.id);
                      }
                    }}
                  />
                ))}
              </ChipRow>
              {switchOrg.isError ? <ErrorBanner error={switchOrg.error} /> : null}
            </Card>
          </>
        ) : null}

        <SectionHeader title="Project scope" />
        <Card>
          <ChipRow>
            <Chip label="Every project" active={project === null} onPress={() => chooseProject(null)} />
            {(snapshot?.projects ?? []).map((p) => (
              <Chip key={p.name} label={p.name} active={project === p.name} onPress={() => chooseProject(p.name)} />
            ))}
          </ChipRow>
        </Card>

        <SectionHeader title="Appearance" />
        <Card>
          <SegmentedControl<ThemeMode>
            value={mode}
            onChange={setMode}
            items={[
              { value: "system", label: "Auto" },
              { value: "dark", label: "Dark" },
              { value: "light", label: "Light" },
            ]}
          />
        </Card>

        <SectionHeader title="Full Web Cockpit" subtitle="Open desktop-only views (Admin Explorer, Settings, Docs, Schedules)" />
        <Card style={{ gap: 8 }}>
          <Button
            label={isWeb ? "Switch to Desktop Cockpit" : "Open Cockpit in Browser"}
            variant="secondary"
            onPress={() => {
              const desktopUrl = withDesktopUiParam(`${controllerUrl}/`);
              if (isWeb) {
                navigateWeb(desktopUrl);
              } else {
                void WebBrowser.openBrowserAsync(desktopUrl);
              }
            }}
          />
          <Button label="Sign out" variant="destructive" onPress={confirmSignOut} />
        </Card>
      </ScrollView>
    </SafeAreaView>
  );
}

const styles = StyleSheet.create({
  root: {
    flex: 1,
  },
  scroll: {
    padding: 16,
    gap: 10,
  },
  orgRow: {
    flexDirection: "row",
    alignItems: "center",
    justifyContent: "space-between",
  },
  orgLabel: {
    fontSize: 11,
    textTransform: "uppercase",
    letterSpacing: 0.7,
  },
});
