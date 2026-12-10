import type { ConfigContext, ExpoConfig } from "expo/config";

const DEFAULT_HOST = process.env.EXPO_PUBLIC_HOTBED_HOST ?? "hotbed.semistrict.com";
const BUNDLE_ID = process.env.EXPO_PUBLIC_IOS_BUNDLE_ID ?? "com.semistrict.hotbed";

export default ({ config }: ConfigContext): ExpoConfig => ({
  ...config,
  name: "Hotbed",
  slug: "hotbed",
  version: "0.1.0",
  orientation: "portrait",
  icon: "./assets/icon.png",
  scheme: "hotbed",
  userInterfaceStyle: "automatic",
  backgroundColor: "#0e0b09",
  ios: {
    supportsTablet: true,
    bundleIdentifier: BUNDLE_ID,
    associatedDomains: [`applinks:${DEFAULT_HOST}`, `webcredentials:${DEFAULT_HOST}`],
    infoPlist: {
      ITSAppUsesNonExemptEncryption: false,
    },
  },
  android: {
    package: BUNDLE_ID,
    intentFilters: [
      {
        action: "VIEW",
        autoVerify: true,
        data: [
          {
            scheme: "https",
            host: DEFAULT_HOST,
            pathPrefix: "/",
          },
        ],
        category: ["BROWSABLE", "DEFAULT"],
      },
    ],
  },
  web: {
    bundler: "metro",
    output: "single",
    favicon: "./assets/icon.png",
  },
  plugins: [
    [
      "expo-router",
      {
        origin: `https://${DEFAULT_HOST}`,
      },
    ],
    "expo-secure-store",
  ],
  experiments: {
    typedRoutes: true,
  },
  extra: {
    defaultControllerUrl: `https://${DEFAULT_HOST}`,
  },
});
