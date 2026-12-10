# @hotbed/mobile

React Native (Expo Router) mobile app for Hotbed, sharing protobuf types, Connect-RPC clients, domain logic, design tokens, Universal Link routing, and React Query view models with the web cockpit via `@hotbed/core`.

## Development

```sh
pnpm install
pnpm mobile:start        # Expo dev server
pnpm mobile:web          # Expo dev server in web mode (React Native Web)
pnpm mobile:build:web    # Export static React Native Web SPA to mobile/dist
pnpm mobile:preview:web  # Serve mobile/dist on 127.0.0.1:8089 with same-origin Hotbed proxy
pnpm mobile:ios          # Prebuild & run on iOS simulator / device
pnpm mobile:android      # Prebuild & run on Android emulator / device
```

## iOS Universal Links

- `mobile/app.config.ts` declares `associatedDomains: ["applinks:hotbed.semistrict.com", "webcredentials:hotbed.semistrict.com"]` and custom scheme `hotbed://`.
- `cf-controller/src/universal-links.ts` serves `/.well-known/apple-app-site-association` (and `/apple-app-site-association`) unauthenticated, excluding `/auth/*` and API/tunnel paths so Bouncer browser sign-in stays in Safari while cockpit deep links open natively.
- Set `IOS_APP_IDS` in `cf-controller/cloudflare.config.ts` to `<APPLE_TEAM_ID>.com.semistrict.hotbed` and deploy `cf-controller` for iOS to verify Universal Links on `hotbed.semistrict.com`.
- `mobile/app/+native-intent.tsx` uses `@hotbed/core/routing`'s `parseHotbedUrl` + `routeToExpoPath` to route `/questions/:id`, `/board/:id`, `/tasks`, `/commands/:id`, `/sessions/:id`, `/reviews/:id`, `/ci/:id`, `/nodes/:hostname`, and `/cluster` directly into native screens, and gracefully hands desktop-only routes (such as `/admin-explorer` or `/settings`) off to Safari.
