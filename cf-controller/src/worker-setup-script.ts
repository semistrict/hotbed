import { bakedPublicBuilds, type BuildsEnv, type PublicBuildAsset } from "./builds.ts";

export interface WorkerSetupScriptSpec {
	controller: string;
	buildNumber: number;
	preferAuthProxy?: boolean;
	assets: Record<string, PublicBuildAsset>;
}

const ORIGIN_RE = /^https?:\/\/[a-zA-Z0-9._:-]+$/;
const SHA256_RE = /^[0-9a-f]{64}$/;

function shQuote(s: string): string {
	return `'${s.replace(/'/g, "'\\''")}'`;
}

export function renderWorkerSetupScript(spec: WorkerSetupScriptSpec): string {
	const controller = spec.controller.trim().replace(/\/+$/, "");
	if (!ORIGIN_RE.test(controller)) {
		throw new Error(`invalid controller origin: ${controller}`);
	}

	const caseLines: string[] = [];
	for (const key of ["linux-amd64", "linux-arm64", "darwin-arm64"]) {
		const a = spec.assets[key];
		if (!a || !a.url || !SHA256_RE.test(a.sha256.toLowerCase())) continue;
		caseLines.push(
			`    ${key})`,
			`      DOWNLOAD_URL=${shQuote(a.url)}`,
			`      WANT_SHA=${shQuote(a.sha256.toLowerCase())}`,
			`      ;;`,
		);
	}
	const bakedBlock =
		caseLines.length > 0
			? `  if [[ "$PREFER_AUTH_BUILD" -eq 0 || -z "$TOKEN" ]]; then\n    case "\${OS}-\${ARCH}" in\n${caseLines.map((l) => `  ${l}`).join("\n")}\n    esac\n  fi`
			: "  :";

	return `#!/usr/bin/env bash
# Hotbed worker setup bootstrapper.
# Usage:
#   curl -fsSL ${controller}/worker-setup.sh | sudo bash
#   curl -fsSL ${controller}/worker-setup.sh | sudo bash -s -- --token hbj_...
set -euo pipefail

main() {
  local CTRL=${shQuote(controller)}
  local PREFER_AUTH_BUILD=${spec.preferAuthProxy ? "1" : "0"}
  local OS ARCH BIN DOWNLOAD_URL="" DOWNLOAD_PATH="" WANT_SHA="" TOKEN="\${HOTBED_TOKEN:-}"

  case "$(uname -s)" in
    Linux)  OS="linux" ;;
    Darwin) OS="darwin" ;;
    *)
      echo "hotbed: unsupported OS: $(uname -s) (Linux or macOS required)" >&2
      exit 1
      ;;
  esac

  case "$(uname -m)" in
    x86_64|amd64)  ARCH="amd64" ;;
    aarch64|arm64) ARCH="arm64" ;;
    *)
      echo "hotbed: unsupported architecture: $(uname -m) (amd64 or arm64 required)" >&2
      exit 1
      ;;
  esac

  if [[ "$OS" == "linux" ]]; then
    if [[ "$(id -u)" -ne 0 ]]; then
      echo "hotbed: Linux worker setup requires root privileges." >&2
      echo "  Run: curl -fsSL $CTRL/worker-setup.sh | sudo bash" >&2
      exit 1
    fi
    BIN="/usr/local/bin/hotbed"
  else
    if [[ "$(id -u)" -eq 0 ]]; then
      echo "hotbed: on macOS, run worker setup as your user (without sudo)." >&2
      echo "  Run: curl -fsSL $CTRL/worker-setup.sh | bash" >&2
      exit 1
    fi
    BIN="\${HOME}/.local/bin/hotbed"
  fi

  if ! command -v curl >/dev/null 2>&1; then
    echo "hotbed: curl is required" >&2
    exit 1
  fi

  # Extract --token if supplied so private-repo / dev controllers can authenticate GetBuild.
  local prev="" arg
  for arg in "$@"; do
    if [[ "$prev" == "--token" ]]; then
      TOKEN="$arg"
      prev=""
      continue
    fi
    case "$arg" in
      --token)   prev="--token" ;;
      --token=*) TOKEN="\${arg#--token=}" ;;
    esac
  done

${bakedBlock}

  if [[ -z "$DOWNLOAD_URL" || -z "$WANT_SHA" ]]; then
    if [[ -z "$TOKEN" ]]; then
      echo "hotbed: this server does not advertise a public binary download URL; pass --token hbj_... or set HOTBED_TOKEN" >&2
      exit 1
    fi
    local meta
    meta="$(curl -fsS -m 30 --retry 3 --retry-all-errors \\
      -X POST "$CTRL/hotbed.v1.ClusterService/GetBuild" \\
      -H "Authorization: Bearer $TOKEN" \\
      -H 'Content-Type: application/json' \\
      --data-binary "{\\"os\\":\\"$OS\\",\\"arch\\":\\"$ARCH\\"}")"
    if command -v python3 >/dev/null 2>&1; then
      DOWNLOAD_URL="$(printf '%s' "$meta" | python3 -Ic 'import json,sys; print(json.load(sys.stdin).get("downloadUrl",""))')"
      DOWNLOAD_PATH="$(printf '%s' "$meta" | python3 -Ic 'import json,sys; print(json.load(sys.stdin).get("path",""))')"
      WANT_SHA="$(printf '%s' "$meta" | python3 -Ic 'import json,sys; print(json.load(sys.stdin).get("sha256",""))')"
    else
      DOWNLOAD_URL="$(printf '%s' "$meta" | sed -n 's/.*"downloadUrl"[[:space:]]*:[[:space:]]*"\\([^"]*\\)".*/\\1/p')"
      DOWNLOAD_PATH="$(printf '%s' "$meta" | sed -n 's/.*"path"[[:space:]]*:[[:space:]]*"\\([^"]*\\)".*/\\1/p')"
      WANT_SHA="$(printf '%s' "$meta" | sed -n 's/.*"sha256"[[:space:]]*:[[:space:]]*"\\([^"]*\\)".*/\\1/p')"
    fi
  fi

  if [[ -z "$WANT_SHA" || ( -z "$DOWNLOAD_URL" && -z "$DOWNLOAD_PATH" ) ]]; then
    echo "hotbed: could not resolve hotbed binary for \${OS}/\${ARCH} from $CTRL" >&2
    exit 1
  fi

  sha256_file() {
    if command -v sha256sum >/dev/null 2>&1; then
      sha256sum "$1" | awk '{print $1}'
    elif command -v shasum >/dev/null 2>&1; then
      shasum -a 256 "$1" | awk '{print $1}'
    else
      echo "hotbed: sha256sum or shasum is required to verify binary integrity" >&2
      return 1
    fi
  }

  local need_download=1
  if [[ -x "$BIN" ]]; then
    local have_sha=""
    have_sha="$(sha256_file "$BIN" 2>/dev/null || true)"
    if [[ "$have_sha" == "$WANT_SHA" ]]; then
      need_download=0
    fi
  fi

  if [[ "$need_download" -eq 1 ]]; then
    mkdir -p "$(dirname "$BIN")"
    local tmp
    tmp="$(mktemp "$BIN.XXXXXX")"
    trap 'rm -f "\${tmp:-}"' EXIT
    echo "hotbed: downloading hotbed (\${OS}/\${ARCH})..." >&2
    if [[ -n "$DOWNLOAD_URL" ]]; then
      if ! curl -fsSL --retry 5 -o "$tmp" "$DOWNLOAD_URL"; then
        if [[ -z "$TOKEN" ]]; then
          echo "hotbed: download from $DOWNLOAD_URL failed; if this server uses private releases, pass --token hbj_... or set HOTBED_TOKEN" >&2
        fi
        exit 1
      fi
    else
      curl -fsSL --retry 5 -H "Authorization: Bearer $TOKEN" -o "$tmp" "$CTRL$DOWNLOAD_PATH"
    fi
    local got_sha
    got_sha="$(sha256_file "$tmp")"
    if [[ "$got_sha" != "$WANT_SHA" ]]; then
      echo "hotbed: checksum mismatch for $BIN (got $got_sha, want $WANT_SHA)" >&2
      exit 1
    fi
    chmod 0755 "$tmp"
    mv -f "$tmp" "$BIN"
    trap - EXIT
  fi

  exec "$BIN" worker setup "$CTRL" "$@"
}

main "$@"
`;
}

export function handleWorkerSetupScript(request: Request, url: URL, env: BuildsEnv): Response {
	if (request.method !== "GET" && request.method !== "HEAD") {
		return new Response("Method Not Allowed", {
			status: 405,
			headers: { Allow: "GET, HEAD" },
		});
	}
	const manifest = bakedPublicBuilds(env, url.origin);
	const script = renderWorkerSetupScript({
		controller: url.origin,
		buildNumber: manifest.buildNumber,
		preferAuthProxy: manifest.preferAuthProxy,
		assets: manifest.assets,
	});
	return new Response(request.method === "HEAD" ? null : script, {
		status: 200,
		headers: {
			"Content-Type": "text/x-shellscript; charset=utf-8",
			"Cache-Control": "no-store",
			"X-Content-Type-Options": "nosniff",
		},
	});
}
