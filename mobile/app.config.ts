import type { ConfigContext, ExpoConfig } from "expo/config";

const DEFAULT_HOST = process.env.EXPO_PUBLIC_HOTBED_HOST ?? "hotbed.semistrict.com";
const BUNDLE_ID = process.env.EXPO_PUBLIC_IOS_BUNDLE_ID ?? "com.semistrict.hotbed";

export default ({ config }: ConfigContext): ExpoConfig => ({
  ...config,
  name: "Hotbed",
  slug: "hotbed",
  version: "0.1.0",
  orientation: "portrait",
  scheme: "hotbed",
  userInterfaceStyle: "automatic",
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
