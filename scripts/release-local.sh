#!/usr/bin/env bash
# Build, upload to Cloudflare R2 (hotbed-builds), and deploy hotbed locally
# without waiting on GitHub Actions or GitHub Releases.
#
# Usage:
#   scripts/release-local.sh [--build N] [--skip-ui] [--no-upgrade] [--allow-unpushed] [--dry-run]
#
# Invariants (matching .github/workflows/build.yml):
#   1. Clean git working tree, HEAD is a descendant of the currently live Worker commit,
#      and HEAD is already pushed to origin/main (unless --allow-unpushed is passed).
#   2. Build number is strictly greater than the live controller build and any build in R2.
#   3. All 5 platform binaries (hotbed-{linux-amd64,linux-arm64,darwin-arm64} and
#      hotbed-guestd-linux-{amd64,arm64}) plus SHA256SUMS are uploaded to R2 BEFORE
#      cf-controller is deployed announcing that build.
#   4. Worker deployment is tagged build-<N> with message "build-<N> (<sha40>)" and
#      uses deferred Durable Object rollout so CI's guard recognizes it and never
#      rolls back past it.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"

BUCKET="${HOTBED_BUILDS_BUCKET:-hotbed-builds}"
WORKER="${HOTBED_WORKER_NAME:-hotbed-controller}"
CONTROLLER_URL="${HOTBED_CONTROLLER:-https://hotbed.semistrict.com}"
BUILD_NUM=""
SKIP_UI=0
NO_UPGRADE=0
ALLOW_UNPUSHED=0
DRY_RUN=0

while [[ $# -gt 0 ]]; do
  case "$1" in
    --build)
      BUILD_NUM="${2:?--build requires a positive integer}"
      shift 2
      ;;
    --skip-ui)
      SKIP_UI=1
      shift
      ;;
    --no-upgrade)
      NO_UPGRADE=1
      shift
      ;;
    --allow-unpushed)
      ALLOW_UNPUSHED=1
      shift
      ;;
    --dry-run)
      DRY_RUN=1
      shift
      ;;
    -h|--help)
      sed -n '2,20p' "$0"
      exit 0
      ;;
    *)
      echo "release-local.sh: unknown option: $1" >&2
      exit 2
      ;;
  esac
done

for cmd in go pnpm cf jq curl; do
  if ! command -v "$cmd" >/dev/null 2>&1; then
    echo "release-local.sh: required command not found: $cmd" >&2
    exit 1
  fi
done

sha256_file() {
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "$1" | awk '{print $1}'
  else
    shasum -a 256 "$1" | awk '{print $1}'
  fi
}

# 1. Fail-closed git & live-deployment guards.
if [[ -n "$(git status --porcelain)" ]]; then
  echo "release-local.sh: working tree has uncommitted changes; commit and test before releasing" >&2
  exit 1
fi

SHA="$(git rev-parse HEAD)"
SHORT_SHA="${SHA:0:12}"

if [[ "$ALLOW_UNPUSHED" -eq 0 ]]; then
  git fetch origin main --quiet
  if ! git merge-base --is-ancestor "$SHA" origin/main 2>/dev/null; then
    echo "release-local.sh: HEAD ($SHORT_SHA) is not on origin/main. Push to main first (or pass --allow-unpushed only for emergencies)." >&2
    exit 1
  fi
  if [[ "$SHA" != "$(git rev-parse origin/main)" ]]; then
    echo "release-local.sh: HEAD ($SHORT_SHA) is behind origin/main ($(git rev-parse --short=12 origin/main)). Rebase onto origin/main first." >&2
    exit 1
  fi
fi

# Query live controller build & commit via /healthz.
HEALTH_JSON="$(curl -fsS -m 15 "${CONTROLLER_URL%/}/healthz")"
LIVE_BUILD="$(printf '%s' "$HEALTH_JSON" | jq -r '.build // 0')"
LIVE_SHA="$(printf '%s' "$HEALTH_JSON" | jq -r '.commit // ""')"
if ! [[ "$LIVE_BUILD" =~ ^[0-9]+$ ]]; then
  LIVE_BUILD=0
fi

if [[ -n "$LIVE_SHA" && "$LIVE_SHA" != "$SHA" ]]; then
  if ! git merge-base --is-ancestor "$LIVE_SHA" "$SHA" 2>/dev/null; then
    echo "release-local.sh: refusing to deploy $SHORT_SHA because live controller runs non-ancestor commit ${LIVE_SHA:0:12} (build $LIVE_BUILD)" >&2
    echo "  Fetch/rebase onto origin/main so you do not roll back another deployment." >&2
    exit 1
  fi
fi

# 2. Pick a strictly monotonic build number above live controller, R2 builds/, and local build-* tags.
MAX_BUILD="$LIVE_BUILD"

# Check existing R2 builds/<N>/ prefixes (best-effort; cf r2 objects list returns an array or object).
R2_MAX="$(
  cf r2 objects list --bucket-name "$BUCKET" --prefix "builds/" 2>/dev/null \
    | jq -r '(if type == "array" then . else (.objects // .result // []) end)[]? | .key // empty' \
    | sed -n 's|^builds/\([0-9][0-9]*\)/.*|\1|p' \
    | sort -n | tail -n 1 || true
)"
if [[ "$R2_MAX" =~ ^[0-9]+$ ]] && (( R2_MAX > MAX_BUILD )); then
  MAX_BUILD="$R2_MAX"
fi

TAG_MAX="$(
  git tag -l 'build-*' \
    | sed -n 's/^build-\([0-9][0-9]*\)$/\1/p' \
    | sort -n | tail -n 1 || true
)"
if [[ "$TAG_MAX" =~ ^[0-9]+$ ]] && (( TAG_MAX > MAX_BUILD )); then
  MAX_BUILD="$TAG_MAX"
fi

if [[ -n "$BUILD_NUM" ]]; then
  if ! [[ "$BUILD_NUM" =~ ^[0-9]+$ ]] || (( BUILD_NUM <= MAX_BUILD )); then
    echo "release-local.sh: --build $BUILD_NUM must be a positive integer > $MAX_BUILD" >&2
    exit 1
  fi
else
  BUILD_NUM=$((MAX_BUILD + 1))
fi

echo "==> Releasing hotbed build-${BUILD_NUM} (${SHORT_SHA}) via R2 (${BUCKET}) + Worker (${WORKER})"
echo "    Live before release: build ${LIVE_BUILD} (${LIVE_SHA:0:12})"

if [[ "$DRY_RUN" -eq 1 ]]; then
  echo "[dry-run] Would build 5 binaries, upload to r2://${BUCKET}/builds/${BUILD_NUM}/, and deploy ${WORKER}"
  exit 0
fi

OUT_DIR="$(mktemp -d)"
trap 'rm -rf "$OUT_DIR"' EXIT

# 3. Cross-compile all 5 binaries in parallel.
echo "==> Building hotbed + hotbed-guestd binaries for build ${BUILD_NUM}..."
pids=()
for p in linux/amd64 linux/arm64 darwin/arm64; do
  os="${p%/*}"
  arch="${p#*/}"
  (
    CGO_ENABLED=0 GOOS="$os" GOARCH="$arch" go build -trimpath \
      -ldflags "-X github.com/semistrict/hotbed/internal/version.build=${BUILD_NUM}" \
      -o "${OUT_DIR}/hotbed-${os}-${arch}" ./cmd/hotbed
  ) &
  pids+=($!)
done
for p in linux/amd64 linux/arm64; do
  os="${p%/*}"
  arch="${p#*/}"
  (
    # Omit VCS metadata so unchanged hotbed-guestd stays byte-identical and does
    # not invalidate VM base images (matching .github/workflows/build.yml).
    CGO_ENABLED=0 GOOS="$os" GOARCH="$arch" go build -trimpath -buildvcs=false \
      -o "${OUT_DIR}/hotbed-guestd-${os}-${arch}" ./cmd/hotbed-guestd
  ) &
  pids+=($!)
done
for pid in "${pids[@]}"; do
  wait "$pid"
done

(
  cd "$OUT_DIR"
  for f in hotbed-darwin-arm64 hotbed-guestd-linux-amd64 hotbed-guestd-linux-arm64 hotbed-linux-amd64 hotbed-linux-arm64; do
    printf '%s  %s\n' "$(sha256_file "$f")" "$f"
  done > SHA256SUMS
)
echo "==> Built binaries:"
ls -lh "$OUT_DIR"

# 4. Build cockpit UI assets.
if [[ "$SKIP_UI" -eq 0 ]]; then
  echo "==> Building ui/dist..."
  if [[ ! -d ui/node_modules ]]; then
    pnpm -C ui install --frozen-lockfile
  fi
  pnpm -C ui build
elif [[ ! -d ui/dist ]]; then
  echo "release-local.sh: --skip-ui set but ui/dist does not exist" >&2
  exit 1
fi

# 5. Upload all binaries + SHA256SUMS to R2 BEFORE deploying the Worker.
echo "==> Uploading build-${BUILD_NUM} assets to r2://${BUCKET}/builds/${BUILD_NUM}/..."
upload_pids=()
for f in "$OUT_DIR"/*; do
  name="$(basename "$f")"
  (
    cf r2 objects put "builds/${BUILD_NUM}/${name}" \
      --bucket-name "$BUCKET" \
      --content-type "application/octet-stream" \
      --file "$f" >/dev/null
  ) &
  upload_pids+=($!)
done
for pid in "${upload_pids[@]}"; do
  wait "$pid"
done
echo "==> Uploaded all 6 files to r2://${BUCKET}/builds/${BUILD_NUM}/"

# 6. Deploy cf-controller with stamped build metadata and deferred DO rollout.
echo "==> Deploying ${WORKER} announcing build-${BUILD_NUM} (${SHORT_SHA})..."
if [[ ! -d cf-controller/node_modules ]]; then
  pnpm -C cf-controller install --frozen-lockfile
fi
SUMS_CONTENT="$(cat "$OUT_DIR/SHA256SUMS")"
(
  cd cf-controller
  HOTBED_BUILD_NUMBER="${BUILD_NUM}" \
  HOTBED_GIT_COMMIT="${SHA}" \
  HOTBED_BUILD_SHA256SUMS="${SUMS_CONTENT}" \
    cf deploy --force --tag "build-${BUILD_NUM}" --message "build-${BUILD_NUM} (${SHA})"
)

VID="$(cf workers deployments list --worker "$WORKER" | jq -r '.deployments[0].versions[0].version_id')"
if [[ -z "$VID" || "$VID" == "null" ]]; then
  echo "release-local.sh: failed to resolve deployed version_id for ${WORKER}" >&2
  exit 1
fi
cf workers deployments create \
  --worker "$WORKER" \
  --strategy percentage \
  --versions "[{\"version_id\":\"${VID}\",\"percentage\":100}]" \
  --durable-objects-code-update-mode deferred \
  --durable-objects-code-update-max-delay 30 >/dev/null

# 7. Wait for deferred DO rollout (max-delay 30s) to report build-${BUILD_NUM}, then upgrade local CLI.
echo "==> Waiting for live controller DO to roll over to build ${BUILD_NUM}..."
NEW_BUILD=""
NEW_VER=""
for _ in $(seq 1 30); do
  NEW_HEALTH="$(curl -fsS -m 15 "${CONTROLLER_URL%/}/healthz" 2>/dev/null || true)"
  NEW_BUILD="$(printf '%s' "$NEW_HEALTH" | jq -r '.build // 0' 2>/dev/null || echo 0)"
  NEW_VER="$(printf '%s' "$NEW_HEALTH" | jq -r '.version // ""' 2>/dev/null || true)"
  if [[ "$NEW_BUILD" == "$BUILD_NUM" ]]; then
    break
  fi
  sleep 2
done
echo "    Live controller: ${NEW_VER}"
if [[ "$NEW_BUILD" != "$BUILD_NUM" ]]; then
  echo "release-local.sh: warning: /healthz reported build ${NEW_BUILD}, expected ${BUILD_NUM}" >&2
fi

if [[ "$NO_UPGRADE" -eq 0 ]] && command -v hotbed >/dev/null 2>&1; then
  echo "==> Upgrading local hotbed CLI from Cloudflare Worker/R2..."
  hotbed upgrade
  hotbed version
fi

echo "==> Done! Fleet nodes will auto-upgrade to build ${BUILD_NUM} from Cloudflare R2."
