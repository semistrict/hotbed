import type { GetCIArtifactResponse } from "../api";

/**
 * Normalizes a controller-issued CI artifact download URL so browser downloads
 * stay same-origin when accessed via either the custom domain or workers.dev.
 */
export function resolveCIArtifactFetchUrl(downloadUrl: string, currentOrigin: string): string {
  const trimmed = downloadUrl.trim();
  if (!trimmed) {
    throw new Error("artifact download URL is empty");
  }
  const base = currentOrigin.replace(/\/+$/, "");
  if (trimmed.startsWith("/")) {
    return base ? `${base}${trimmed}` : trimmed;
  }
  try {
    const parsed = new URL(trimmed);
    if (parsed.pathname.startsWith("/ci-artifacts/") && base) {
      return `${base}${parsed.pathname}${parsed.search}`;
    }
    return parsed.toString();
  } catch {
    return trimmed;
  }
}

/** Returns a safe `.tar` download filename for a CI artifact name. */
export function ciArtifactFilename(name: string): string {
  const safe = name.trim().replace(/[/\\]+/g, "_") || "artifact";
  return safe.endsWith(".tar") ? safe : `${safe}.tar`;
}

export interface DownloadCIArtifactDeps {
  getArtifact: (req: { runId: string; name: string }) => Promise<GetCIArtifactResponse>;
  fetchImpl?: typeof fetch;
  origin?: string;
  saveBlob?: (blob: Blob, filename: string) => void;
}

function saveBlobInBrowser(blob: Blob, filename: string): void {
  const url = URL.createObjectURL(blob);
  try {
    const a = document.createElement("a");
    a.href = url;
    a.download = filename;
    a.click();
  } finally {
    URL.revokeObjectURL(url);
  }
}

/**
 * Mints a short-lived read-only artifact download token via `GetCIArtifact`,
 * streams the `.tar` archive from `/ci-artifacts/...` using a Bearer header
 * (keeping the token out of URLs and browser history), and saves it locally.
 */
export async function downloadCIArtifact(runId: string, name: string, deps: DownloadCIArtifactDeps): Promise<void> {
  const resp = await deps.getArtifact({ runId, name });
  const art = resp.artifact;
  if (!art?.downloadUrl || !art.downloadToken) {
    throw new Error(`controller returned no download credentials for artifact "${name}"`);
  }
  const origin = deps.origin ?? (typeof window !== "undefined" ? window.location.origin : "");
  const fetchUrl = resolveCIArtifactFetchUrl(art.downloadUrl, origin);
  const fetchFn = deps.fetchImpl ?? fetch;
  const res = await fetchFn(fetchUrl, {
    method: "GET",
    headers: {
      Authorization: `Bearer ${art.downloadToken}`,
    },
  });
  if (!res.ok) {
    const body = (await res.text().catch(() => "")).trim();
    throw new Error(`download failed (HTTP ${res.status})${body ? `: ${body}` : ""}`);
  }
  const blob = await res.blob();
  const save = deps.saveBlob ?? saveBlobInBrowser;
  save(blob, ciArtifactFilename(art.name || name));
}
