import { useEffect, useRef, useState } from "react";
import { KeyboardAvoidingView, Platform, ScrollView, StyleSheet, Text, View } from "react-native";
import { SafeAreaView } from "react-native-safe-area-context";
import * as WebBrowser from "expo-web-browser";
import { fetch as expoFetch } from "expo/fetch";
import {
  createHotbedHttp,
  fetchAuthMeWith,
  pollDeviceLogin,
  startDeviceLogin,
  type DeviceLoginStart,
} from "@hotbed/core";
import { DEFAULT_CONTROLLER_URL, useMobileSession } from "../auth/SessionProvider";
import { useTheme } from "../theme/ThemeProvider";
import { Button, Card, ErrorBanner, MONO_FONT, TextInputField } from "./ui";

export function SignInScreen() {
  const { palette } = useTheme();
  const { controllerUrl, signIn } = useMobileSession();

  const [url, setUrl] = useState(controllerUrl || DEFAULT_CONTROLLER_URL);
  const [showTokenMode, setShowTokenMode] = useState(false);
  const [tokenInput, setTokenInput] = useState("");
  const [device, setDevice] = useState<DeviceLoginStart | null>(null);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);

  const cancelPollRef = useRef(false);

  useEffect(() => {
    return () => {
      cancelPollRef.current = true;
    };
  }, []);

  const startBouncerSignIn = async () => {
    setError(null);
    setBusy(true);
    cancelPollRef.current = false;
    const baseUrl = url.trim().replace(/\/+$/, "") || DEFAULT_CONTROLLER_URL;
    const f = expoFetch as unknown as typeof globalThis.fetch;

    try {
      const challenge = await startDeviceLogin(baseUrl, f);
      setDevice(challenge);
      void WebBrowser.openBrowserAsync(challenge.verificationUriComplete);

      let intervalMs = Math.max(challenge.interval, 2) * 1000;
      const deadline = Date.now() + Math.max(challenge.expiresIn, 300) * 1000;

      while (!cancelPollRef.current && Date.now() < deadline) {
        await new Promise<void>((r) => setTimeout(r, intervalMs));
        if (cancelPollRef.current) return;

        const res = await pollDeviceLogin(baseUrl, challenge.deviceToken, f);
        if (res.status === "pending") {
          if (res.interval) intervalMs = Math.max(res.interval, 2) * 1000;
          continue;
        }
        if (res.status === "approved") {
          setDevice(null);
          await WebBrowser.dismissBrowser().catch(() => {});
          await signIn(baseUrl, res.sessionToken, res.refreshAt);
          return;
        }
        throw new Error(res.error);
      }

      if (!cancelPollRef.current) {
        throw new Error("Sign-in timed out before approval completed.");
      }
    } catch (err) {
      if (!cancelPollRef.current) {
        setError(err instanceof Error ? err.message : String(err));
      }
    } finally {
      setDevice(null);
      setBusy(false);
    }
  };

  const cancelDeviceFlow = () => {
    cancelPollRef.current = true;
    setDevice(null);
    setBusy(false);
  };

  const submitTokenSignIn = async () => {
    const cleanUrl = url.trim().replace(/\/+$/, "") || DEFAULT_CONTROLLER_URL;
    const cleanToken = tokenInput.trim();
    if (!cleanToken) {
      setError("Paste an API token (hbu_...) or owner token.");
      return;
    }
    setError(null);
    setBusy(true);
    try {
      const http = createHotbedHttp({
        baseUrl: cleanUrl,
        getToken: () => cleanToken,
        fetch: expoFetch as unknown as typeof globalThis.fetch,
      });
      const me = await fetchAuthMeWith(http);
      if (!me?.authenticated) {
        throw new Error("Token was rejected by the controller.");
      }
      await signIn(cleanUrl, cleanToken);
    } catch (err) {
      setError(err instanceof Error ? err.message : String(err));
    } finally {
      setBusy(false);
    }
  };

  return (
    <SafeAreaView style={[styles.root, { backgroundColor: palette.background }]}>
      <KeyboardAvoidingView behavior={Platform.OS === "ios" ? "padding" : undefined} style={{ flex: 1 }}>
        <ScrollView contentContainerStyle={styles.scroll} keyboardShouldPersistTaps="handled">
          <View style={styles.brand}>
            <View style={[styles.emberBadge, { backgroundColor: palette.emberWash, borderColor: palette.primary }]}>
              <Text style={[styles.emberMark, { color: palette.primary }]}>● hotbed</Text>
            </View>
            <Text style={[styles.heading, { color: palette.foreground }]}>Cockpit in your pocket</Text>
            <Text style={[styles.sub, { color: palette.mutedForeground }]}>
              Answer agent questions, follow builds and CI, review findings, and keep an eye on your fleet.
            </Text>
          </View>

          <Card style={{ gap: 14 }}>
            <TextInputField
              label="Controller URL"
              value={url}
              onChangeText={setUrl}
              autoCapitalize="none"
              autoCorrect={false}
              keyboardType="url"
              placeholder="https://hotbed.semistrict.com"
              editable={!busy}
            />

            {error ? <ErrorBanner error={error} /> : null}

            {device ? (
              <View style={[styles.deviceBox, { backgroundColor: palette.secondary, borderColor: palette.primary }]}>
                <Text style={[styles.deviceLabel, { color: palette.mutedForeground }]}>One-time code</Text>
                <Text style={[styles.deviceCode, { color: palette.primary }]} selectable>
                  {device.userCode || "Approve in browser"}
                </Text>
                <Text style={[styles.deviceHint, { color: palette.mutedForeground }]}>
                  Finish approving in your browser — this app will sign in automatically.
                </Text>
                <View style={styles.deviceActions}>
                  <Button
                    label="Open browser again"
                    variant="secondary"
                    onPress={() => void WebBrowser.openBrowserAsync(device.verificationUriComplete)}
                    style={{ flex: 1 }}
                  />
                  <Button label="Cancel" variant="ghost" onPress={cancelDeviceFlow} />
                </View>
              </View>
            ) : (
              <Button label="Sign in with Hotbed" onPress={startBouncerSignIn} loading={busy && !showTokenMode} />
            )}

            <Button
              label={showTokenMode ? "Hide token sign-in" : "Sign in with API or owner token"}
              variant="ghost"
              disabled={busy && !showTokenMode}
              onPress={() => {
                setShowTokenMode((v) => !v);
                setError(null);
              }}
            />

            {showTokenMode ? (
              <View style={{ gap: 10 }}>
                <TextInputField
                  label="Bearer Token"
                  value={tokenInput}
                  onChangeText={setTokenInput}
                  autoCapitalize="none"
                  autoCorrect={false}
                  secureTextEntry
                  placeholder="hbu_... or owner token"
                />
                <Button
                  label="Connect with token"
                  variant="secondary"
                  loading={busy}
                  onPress={submitTokenSignIn}
                />
              </View>
            ) : null}
          </Card>
        </ScrollView>
      </KeyboardAvoidingView>
    </SafeAreaView>
  );
}

const styles = StyleSheet.create({
  root: {
    flex: 1,
  },
  scroll: {
    flexGrow: 1,
    justifyContent: "center",
    padding: 20,
    gap: 24,
  },
  brand: {
    gap: 10,
  },
  emberBadge: {
    alignSelf: "flex-start",
    paddingHorizontal: 10,
    paddingVertical: 4,
    borderRadius: 999,
    borderWidth: 1,
  },
  emberMark: {
    fontFamily: MONO_FONT,
    fontSize: 12,
    fontWeight: "700",
  },
  heading: {
    fontSize: 30,
    fontWeight: "700",
    letterSpacing: -0.6,
  },
  sub: {
    fontSize: 14.5,
    lineHeight: 21,
  },
  deviceBox: {
    borderRadius: 12,
    borderWidth: 1,
    padding: 14,
    gap: 8,
    alignItems: "center",
  },
  deviceLabel: {
    fontFamily: MONO_FONT,
    fontSize: 10.5,
    textTransform: "uppercase",
    letterSpacing: 1.1,
  },
  deviceCode: {
    fontFamily: MONO_FONT,
    fontSize: 26,
    fontWeight: "700",
    letterSpacing: 2,
  },
  deviceHint: {
    fontSize: 12.5,
    textAlign: "center",
    lineHeight: 18,
  },
  deviceActions: {
    flexDirection: "row",
    gap: 8,
    marginTop: 6,
    width: "100%",
  },
});
