type ThreadClick = Pick<MouseEvent, "button" | "defaultPrevented" | "metaKey" | "ctrlKey" | "shiftKey" | "altKey" | "preventDefault"> & {
  currentTarget: Pick<HTMLAnchorElement, "href">;
};

export function threadAddress(href: string | undefined) {
  if (!href) return;
  try {
    const url = new URL(href);
    if (url.protocol !== "https:" || url.port || url.username || url.password) return;
    const d7 = url.hostname === "d7.semistrict.com" || url.hostname.endsWith(".d7.semistrict.com");
    if (!d7 && url.hostname !== "app.t3.codes") return;
    const path = /^\/(?:threads\/)?([^/]+)\/([^/]+)\/?$/.exec(url.pathname);
    if (!path) return;
    return { d7, env: decodeURIComponent(path[1]!), id: decodeURIComponent(path[2]!) };
  } catch {
    return;
  }
}

// Keep the anchor's HTTPS address for copying, modified clicks and browsers
// without a protocol handler. D7 handoffs may have changed both path segments.
export function openD7Thread(event: ThreadClick) {
  if (event.defaultPrevented || event.button !== 0 || event.metaKey || event.ctrlKey || event.shiftKey || event.altKey) return;
  if (/Android|iPhone|iPad|iPod/i.test(navigator.userAgent) ||
      (navigator.platform === "MacIntel" && navigator.maxTouchPoints > 1)) return;

  const href = event.currentTarget.href;
  const address = threadAddress(href);
  if (!address?.d7) return;
  const desktop = `dockyard7://threads/${encodeURIComponent(address.env)}/${encodeURIComponent(address.id)}`;

  // Browsers don't report whether a native app is installed. A switch away
  // from Hotbed cancels the fallback, even if focus returns before the timer.
  const controller = new AbortController();
  const cancel = () => controller.abort();
  const { signal } = controller;
  window.addEventListener("blur", cancel, { signal });
  window.addEventListener("pagehide", cancel, { signal });
  document.addEventListener("visibilitychange", () => {
    if (document.hidden) cancel();
  }, { signal });
  const timer = window.setTimeout(() => {
    cancel();
    // Delayed popups can be blocked. Keep the web conversation reachable.
    const tab = window.open("about:blank", "_blank");
    if (tab) {
      tab.opener = null;
      tab.location.replace(href);
    } else {
      window.location.assign(href);
    }
  }, 1800);
  signal.addEventListener("abort", () => window.clearTimeout(timer), { once: true });
  try {
    window.location.assign(desktop);
    event.preventDefault();
  } catch {
    cancel(); // Let the original anchor handle the click.
  }
}
