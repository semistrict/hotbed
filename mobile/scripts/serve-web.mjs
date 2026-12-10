#!/usr/bin/env node
/**
 * Serves the Expo React Native Web SPA from mobile/dist on loopback and
 * reverse-proxies Hotbed API routes (/hotbed.v1.*, /auth/*, /admin/*, /api/*,
 * /healthz) to HOTBED_CONTROLLER (default: https://hotbed.semistrict.com) so
 * the browser talks same-origin without CORS errors.
 */
import fs from "node:fs";
import http from "node:http";
import https from "node:https";
import path from "node:path";
import { fileURLToPath } from "node:url";

const __dirname = path.dirname(fileURLToPath(import.meta.url));
const DIST_DIR = path.resolve(__dirname, "../dist");
const INDEX_HTML = path.join(DIST_DIR, "index.html");

if (!fs.existsSync(INDEX_HTML)) {
  console.error(`Missing ${INDEX_HTML}. Run \`pnpm --filter @hotbed/mobile build:web\` first.`);
  process.exit(1);
}

const rawTarget = (process.env.HOTBED_CONTROLLER || "https://hotbed.semistrict.com").trim();
const targetUrl = new URL(rawTarget.includes("://") ? rawTarget : `http://${rawTarget}`);
const port = Number(process.env.PORT || 8089);

const API_PREFIXES = ["/hotbed.v1.", "/auth/", "/admin/", "/api/", "/healthz"];

const MIME_TYPES = {
  ".html": "text/html; charset=utf-8",
  ".js": "application/javascript; charset=utf-8",
  ".mjs": "application/javascript; charset=utf-8",
  ".css": "text/css; charset=utf-8",
  ".json": "application/json; charset=utf-8",
  ".svg": "image/svg+xml",
  ".png": "image/png",
  ".jpg": "image/jpeg",
  ".jpeg": "image/jpeg",
  ".webp": "image/webp",
  ".ico": "image/x-icon",
  ".ttf": "font/ttf",
  ".otf": "font/otf",
  ".woff": "font/woff",
  ".woff2": "font/woff2",
  ".map": "application/json; charset=utf-8",
};

function isApiPath(pathname) {
  return API_PREFIXES.some((p) => pathname === p || pathname.startsWith(p));
}

function proxyRequest(req, res) {
  const upstreamUrl = new URL(req.url || "/", targetUrl);
  const client = upstreamUrl.protocol === "https:" ? https : http;
  const headers = { ...req.headers };

  if (upstreamUrl.protocol === "https:") {
    headers.host = upstreamUrl.host;
    if (headers.origin) headers.origin = upstreamUrl.origin;
    if (headers.referer) headers.referer = `${upstreamUrl.origin}/`;
  }
  delete headers["accept-encoding"];

  const upstreamReq = client.request(
    {
      protocol: upstreamUrl.protocol,
      hostname: upstreamUrl.hostname,
      port: upstreamUrl.port || (upstreamUrl.protocol === "https:" ? 443 : 80),
      method: req.method,
      path: `${upstreamUrl.pathname}${upstreamUrl.search}`,
      headers,
    },
    (upstreamRes) => {
      const resHeaders = { ...upstreamRes.headers };
      if (Array.isArray(resHeaders["set-cookie"])) {
        resHeaders["set-cookie"] = resHeaders["set-cookie"].map((c) =>
          c.replace(/;\s*Secure/gi, "").replace(/;\s*Domain=[^;]+/gi, ""),
        );
      }
      res.writeHead(upstreamRes.statusCode || 502, resHeaders);
      upstreamRes.pipe(res);
    },
  );

  upstreamReq.on("error", (err) => {
    if (!res.headersSent) {
      res.writeHead(502, { "Content-Type": "application/json; charset=utf-8" });
    }
    res.end(JSON.stringify({ error: `Proxy error: ${err.message}` }));
  });

  req.pipe(upstreamReq);
}

function serveStatic(req, res, pathname) {
  const decoded = decodeURIComponent(pathname);
  const rel = decoded.replace(/^\/+/, "");
  const candidate = path.resolve(DIST_DIR, rel);

  if (candidate.startsWith(DIST_DIR) && fs.existsSync(candidate) && fs.statSync(candidate).isFile()) {
    const ext = path.extname(candidate).toLowerCase();
    res.writeHead(200, { "Content-Type": MIME_TYPES[ext] || "application/octet-stream" });
    fs.createReadStream(candidate).pipe(res);
    return;
  }

  // SPA fallback for Expo Router client-side routes.
  res.writeHead(200, { "Content-Type": "text/html; charset=utf-8" });
  fs.createReadStream(INDEX_HTML).pipe(res);
}

const server = http.createServer((req, res) => {
  const url = new URL(req.url || "/", `http://${req.headers.host || "127.0.0.1"}`);
  if (isApiPath(url.pathname)) {
    proxyRequest(req, res);
    return;
  }
  serveStatic(req, res, url.pathname);
});

server.listen(port, "127.0.0.1", () => {
  const addr = server.address();
  const actualPort = typeof addr === "object" && addr ? addr.port : port;
  console.log(`Hotbed mobile web listening on http://127.0.0.1:${actualPort} (proxy -> ${targetUrl.origin})`);
});
