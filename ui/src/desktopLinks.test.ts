import { readFileSync } from "node:fs";
import { expect, it } from "vitest";

it("offers one installable Hotbed app from every cockpit deep link", () => {
  const html = readFileSync(new URL("../index.html", import.meta.url), "utf8");
  const href = html.match(/<link rel="manifest" href="([^"]+)"/)?.[1];
  // The controller serves /assets/ without cookies, including during installation.
  expect(href).toMatch(/^\/assets\//);
  const manifest = JSON.parse(readFileSync(new URL(`../public${href}`, import.meta.url), "utf8"));
  expect(manifest.display).toBe("standalone");
  expect(manifest.icons).toContainEqual({ src: "/favicon.svg", sizes: "any", type: "image/svg+xml" });
  // Opening a second link must not replace a review draft in an existing window.
  expect(manifest.launch_handler.client_mode).toBe("navigate-new");
  for (const path of ["/reviews/42?tab=files#comment", "/questions/7", "/sessions/tidy-owl"]) {
    const page = new URL(path, "https://hotbed.example");
    const manifestUrl = new URL(href!, page);
    expect(new URL(manifest.id, manifestUrl).href).toBe(page.origin + "/");
    expect(new URL(manifest.start_url, manifestUrl).href).toBe(page.origin + "/");
    expect(page.href.startsWith(new URL(manifest.scope, manifestUrl).href)).toBe(true);
  }
});
