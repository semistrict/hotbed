#!/usr/bin/env node
/**
 * Builds both the desktop Vite cockpit (@hotbed/ui) and the React Native Web
 * mobile cockpit (@hotbed/mobile) and merges them into ui/dist/ so
 * cf-controller serves both from its single Cloudflare Workers Static Assets
 * directory:
 *   - /                 -> desktop SPA (ui/dist/index.html)
 *   - /assets/<hash>.*  -> desktop Vite assets
 *   - /mobile/          -> mobile React Native Web SPA (ui/dist/mobile/index.html)
 *   - /mobile/icon.png  -> Apple touch icon
 *   - /_expo/...        -> Expo Router JS chunks
 *   - /assets/_node_modules/... -> Expo vector icon fonts & router assets
 */
import { execFileSync } from "node:child_process";
import fs from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";

const __dirname = path.dirname(fileURLToPath(import.meta.url));
const ROOT = path.resolve(__dirname, "..");
const UI_DIST = path.join(ROOT, "ui", "dist");
const MOBILE_DIST = path.join(ROOT, "mobile", "dist");
const MOBILE_ICON = path.join(ROOT, "mobile", "assets", "icon.png");

function run(cmd, args) {
  execFileSync(cmd, args, { cwd: ROOT, stdio: "inherit" });
}

// 1. Build desktop cockpit into ui/dist (Vite cleans ui/dist via emptyOutDir).
run("pnpm", ["--filter", "@hotbed/ui", "build"]);

// 2. Build React Native Web SPA into a clean mobile/dist.
fs.rmSync(MOBILE_DIST, { recursive: true, force: true });
run("pnpm", ["--filter", "@hotbed/mobile", "build:web"]);

const desktopIndex = path.join(UI_DIST, "index.html");
const mobileIndex = path.join(MOBILE_DIST, "index.html");
if (!fs.existsSync(desktopIndex)) {
  throw new Error(`Expected desktop cockpit build at ${desktopIndex}`);
}
if (!fs.existsSync(mobileIndex)) {
  throw new Error(`Expected mobile web build at ${mobileIndex}`);
}

// 3. Merge Expo web static assets into ui/dist without clobbering Vite assets.
const expoDir = path.join(MOBILE_DIST, "_expo");
if (fs.existsSync(expoDir)) {
  fs.cpSync(expoDir, path.join(UI_DIST, "_expo"), { recursive: true, force: true });
}

const mobileAssetsDir = path.join(MOBILE_DIST, "assets");
if (fs.existsSync(mobileAssetsDir)) {
  fs.cpSync(mobileAssetsDir, path.join(UI_DIST, "assets"), { recursive: true, force: true });
}

// 4. Write mobile SPA shell at ui/dist/mobile/index.html with mobile browser chrome tags.
const mobileOutDir = path.join(UI_DIST, "mobile");
fs.mkdirSync(mobileOutDir, { recursive: true });
if (fs.existsSync(MOBILE_ICON)) {
  fs.copyFileSync(MOBILE_ICON, path.join(mobileOutDir, "icon.png"));
  // Desktop installation fetches the manifest and its icons without a session.
  fs.copyFileSync(MOBILE_ICON, path.join(UI_DIST, "assets", "hotbed-icon.png"));
}

let html = fs.readFileSync(mobileIndex, "utf8");
const mobileHeadTags = [
  '    <meta name="theme-color" content="#0e0b09" />',
  '    <meta name="apple-mobile-web-app-capable" content="yes" />',
  '    <meta name="apple-mobile-web-app-status-bar-style" content="black" />',
  '    <link rel="apple-touch-icon" href="/mobile/icon.png" />',
].join("\n");

if (html.includes("</head>") && !html.includes('name="theme-color"')) {
  html = html.replace("</head>", `${mobileHeadTags}\n  </head>`);
}
fs.writeFileSync(path.join(mobileOutDir, "index.html"), html, "utf8");

console.log("Bundled desktop + mobile React Native Web assets into ui/dist");
