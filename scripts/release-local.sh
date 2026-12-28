#!/usr/bin/env bash
# Build, upload to Cloudflare R2 (hotbed-builds), and deploy hotbed locally
# without waiting on GitHub Actions or GitHub Releases.
#
# Usage:
#   scripts/release-local.sh [--build N] [--skip-ui] [--force-ui] [--no-upgrade] [--allow-unpushed] [--dry-run]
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
FORCE_UI=0
NO_UPGRADE=0
ALLOW_UNPUSHED=0
DRY_RUN=0
UPLOAD_CONCURRENCY="${HOTBED_UPLOAD_CONCURRENCY:-2}"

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
    --force-ui)
      FORCE_UI=1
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

OUT_DIR=""
UI_BUILD_PID=""
LOCK_DIR="${TMPDIR:-/tmp}/hotbed-release-local.lock"
LOCK_HELD=0
cleanup() {
  if [[ -n "$UI_BUILD_PID" ]] && kill -0 "$UI_BUILD_PID" 2>/dev/null; then
    kill "$UI_BUILD_PID" 2>/dev/null || true
    wait "$UI_BUILD_PID" 2>/dev/null || true
  fi
  if [[ -n "$OUT_DIR" && -d "$OUT_DIR" ]]; then
    rm -rf "$OUT_DIR"
  fi
  if [[ "$LOCK_HELD" -eq 1 ]]; then
    rm -rf "$LOCK_DIR"
  fi
}
trap cleanup EXIT

acquire_local_lock() {
  local waited=0
  while ! mkdir "$LOCK_DIR" 2>/dev/null; do
    local holder=""
    if [[ -f "$LOCK_DIR/pid" ]]; then
      holder="$(cat "$LOCK_DIR/pid" 2>/dev/null || true)"
    fi
    if [[ "$holder" =~ ^[0-9]+$ ]] && ! kill -0 "$holder" 2>/dev/null; then
      rm -rf "$LOCK_DIR"
      continue
    fi
    if (( waited >= 180 )); then
      echo "release-local.sh: timed out waiting for local release lock $LOCK_DIR (held by pid ${holder:-unknown})" >&2
      exit 1
    fi
    if (( waited == 0 )); then
      echo "==> Waiting for another local release (pid ${holder:-unknown}) to finish..."
    fi
    sleep 2
    waited=$((waited + 2))
  done
  printf '%s\n' "$$" > "$LOCK_DIR/pid"
  LOCK_HELD=1
}

if [[ "$DRY_RUN" -eq 0 ]]; then
  acquire_local_lock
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

# Keep local cf-controller/node_modules in sync with cf-controller/pnpm-lock.yaml
# BEFORE claiming a build number or uploading 250+ MiB of Go binaries to R2, so
# a newly added dependency on main never fails `cf deploy` after upload.
CF_DEPS_STAMP_FILE="cf-controller/.cloudflare/.cf-deps-stamp"
CF_DEPS_STAMP="$(git rev-parse HEAD:cf-controller/pnpm-lock.yaml HEAD:cf-controller/package.json 2>/dev/null | tr '\n' ':' || true)"
if [[ "$DRY_RUN" -eq 0 ]]; then
  if [[ ! -d cf-controller/node_modules || ! -f cf-controller/node_modules/.modules.yaml || ( -n "$CF_DEPS_STAMP" && "$(cat "$CF_DEPS_STAMP_FILE" 2>/dev/null || true)" != "$CF_DEPS_STAMP" ) ]]; then
    echo "==> Syncing cf-controller dependencies (pnpm-lock.yaml changed or node_modules missing)..."
    pnpm -C cf-controller install --frozen-lockfile
    if [[ -n "$CF_DEPS_STAMP" ]]; then
      mkdir -p "$(dirname "$CF_DEPS_STAMP_FILE")"
      printf '%s\n' "$CF_DEPS_STAMP" > "$CF_DEPS_STAMP_FILE"
    fi
  fi
fi

# 2. Pick a strictly monotonic build number above live controller, R2 builds/, and local build-* tags.
MAX_BUILD="$LIVE_BUILD"

# Check existing R2 builds/<N>/ prefixes across all pages so >1000 objects and
# digit-width rollovers (e.g. 999 -> 1000) never hide higher build numbers.
R2_MAX="$(
  last_key=""
  max_n=0
  while :; do
    if [[ -n "$last_key" ]]; then
      page="$(cf r2 objects list --quiet --bucket-name "$BUCKET" --prefix "builds/" --per-page 1000 --start-after "$last_key" 2>/dev/null || true)"
    else
      page="$(cf r2 objects list --quiet --bucket-name "$BUCKET" --prefix "builds/" --per-page 1000 2>/dev/null || true)"
    fi
    count="$(printf '%s' "$page" | jq -r '(if type == "array" then . else (.objects // .result // []) end) | length' 2>/dev/null || echo 0)"
    if ! [[ "$count" =~ ^[0-9]+$ ]] || (( count == 0 )); then
      break
    fi
    page_max="$(
      printf '%s' "$page" \
        | jq -r '(if type == "array" then . else (.objects // .result // []) end)[]? | .key // empty' 2>/dev/null \
        | sed -n 's|^builds/\([0-9][0-9]*\)/.*|\1|p' \
        | sort -n | tail -n 1 || true
    )"
    if [[ "$page_max" =~ ^[0-9]+$ ]] && (( page_max > max_n )); then
      max_n="$page_max"
    fi
    if (( count < 1000 )); then
      break
    fi
    last_key="$(printf '%s' "$page" | jq -r '(if type == "array" then . else (.objects // .result // []) end)[-1].key // empty' 2>/dev/null || true)"
    if [[ -z "$last_key" ]]; then
      break
    fi
  done
  printf '%s' "$max_n"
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

r2_build_exists() {
  local n="$1"
  local count
  count="$(
    cf r2 objects list --quiet --bucket-name "$BUCKET" --prefix "builds/${n}/" --per-page 1 2>/dev/null \
      | jq -r 'if type == "array" then length else ((.objects // .result // []) | length) end' 2>/dev/null || echo 0
  )"
  [[ "$count" =~ ^[0-9]+$ ]] && (( count > 0 ))
}

if [[ -n "$BUILD_NUM" ]]; then
  if ! [[ "$BUILD_NUM" =~ ^[0-9]+$ ]] || (( BUILD_NUM <= MAX_BUILD )); then
    echo "release-local.sh: --build $BUILD_NUM must be a positive integer > $MAX_BUILD" >&2
    exit 1
  fi
  if r2_build_exists "$BUILD_NUM"; then
    echo "release-local.sh: r2://${BUCKET}/builds/${BUILD_NUM}/ already exists; refusing to overwrite existing build assets" >&2
    exit 1
  fi
else
  BUILD_NUM=$((MAX_BUILD + 1))
  while r2_build_exists "$BUILD_NUM"; do
    BUILD_NUM=$((BUILD_NUM + 1))
  done
fi

echo "==> Releasing hotbed build-${BUILD_NUM} (${SHORT_SHA}) via R2 (${BUCKET}) + Worker (${WORKER})"
echo "    Live before release: build ${LIVE_BUILD} (${LIVE_SHA:0:12})"

if [[ "$DRY_RUN" -eq 1 ]]; then
  echo "[dry-run] Would build 5 binaries, upload to r2://${BUCKET}/builds/${BUILD_NUM}/, and deploy ${WORKER}"
  exit 0
fi

OUT_DIR="$(mktemp -d)"

# Claim builds/${BUILD_NUM}/ immediately so concurrent releasers or CI runs
# see the slot is taken and never overwrite our binaries or SHA256SUMS.
CLAIM_VALUE="${SHA}:$(date -u +%s)-$$-${RANDOM}"
printf '%s\n' "$CLAIM_VALUE" > "$OUT_DIR/.claim"
r2_put_with_retry() {
  local key="$1"
  local content_type="$2"
  local file="$3"
  local label="$4"
  local attempt=1
  while true; do
    if cf r2 objects put "$key" \
      --bucket-name "$BUCKET" \
      --content-type "$content_type" \
      --file "$file" >/dev/null; then
      return 0
    fi
    if (( attempt >= 4 )); then
      echo "release-local.sh: failed to upload ${label} after ${attempt} attempts" >&2
      return 1
    fi
    echo "    retrying upload of ${label} (attempt $((attempt + 1))/4)..." >&2
    sleep $((attempt * 2))
    attempt=$((attempt + 1))
  done
}
r2_put_with_retry "builds/${BUILD_NUM}/.claim" "text/plain" "$OUT_DIR/.claim" ".claim"

# Determine whether ui/dist needs rebuilding based on the exact Git tree hashes
# of ui/, mobile/, packages/, scripts/bundle-web-assets.mjs, and pnpm-lock.yaml.
UI_STAMP_FILE="cf-controller/.cloudflare/.ui-dist-stamp"
UI_TREE_STAMP="$(git rev-parse HEAD:ui HEAD:mobile HEAD:packages HEAD:scripts/bundle-web-assets.mjs HEAD:pnpm-lock.yaml 2>/dev/null | tr '\n' ':' || true)"
NEED_UI_BUILD=0
if [[ "$SKIP_UI" -eq 1 ]]; then
  if [[ ! -d ui/dist ]]; then
    echo "release-local.sh: --skip-ui set but ui/dist does not exist" >&2
    exit 1
  fi
elif [[ "$FORCE_UI" -eq 0 && -n "$UI_TREE_STAMP" && -f ui/dist/index.html && -f ui/dist/mobile/index.html && -f "$UI_STAMP_FILE" && "$(cat "$UI_STAMP_FILE" 2>/dev/null || true)" == "$UI_TREE_STAMP" ]]; then
  echo "==> Reusing up-to-date ui/dist (ui/mobile/packages unchanged; pass --force-ui to rebuild)"
else
  NEED_UI_BUILD=1
fi

# Start UI/mobile web build in parallel with Go cross-compilation and R2 uploads
# when needed; ui/dist is only consumed later by `cf deploy`.
UI_BUILD_LOG=""
if [[ "$NEED_UI_BUILD" -eq 1 ]]; then
  echo "==> Building ui/dist (desktop + mobile web) in parallel with Go binaries..."
  UI_BUILD_LOG="${OUT_DIR}/ui-build.log"
  UI_DEPS_STAMP_FILE="cf-controller/.cloudflare/.ui-deps-stamp"
  UI_DEPS_STAMP="$(git rev-parse HEAD:pnpm-lock.yaml 2>/dev/null || true)"
  (
    if [[ ! -d node_modules || ! -d ui/node_modules || ! -d mobile/node_modules || ! -f node_modules/.modules.yaml || ( -n "$UI_DEPS_STAMP" && "$(cat "$UI_DEPS_STAMP_FILE" 2>/dev/null || true)" != "$UI_DEPS_STAMP" ) ]]; then
      pnpm install --frozen-lockfile --filter @hotbed/ui... --filter @hotbed/mobile...
      if [[ -n "$UI_DEPS_STAMP" ]]; then
        mkdir -p "$(dirname "$UI_DEPS_STAMP_FILE")"
        printf '%s\n' "$UI_DEPS_STAMP" > "$UI_DEPS_STAMP_FILE"
      fi
    fi
    node scripts/bundle-web-assets.mjs
    if [[ -n "$UI_TREE_STAMP" ]]; then
      mkdir -p "$(dirname "$UI_STAMP_FILE")"
      printf '%s\n' "$UI_TREE_STAMP" > "$UI_STAMP_FILE"
    fi
  ) > "$UI_BUILD_LOG" 2>&1 &
  UI_BUILD_PID=$!
fi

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
ls -lh "$OUT_DIR"/hotbed-* "$OUT_DIR"/SHA256SUMS

# 4. Upload all binaries + SHA256SUMS to R2 BEFORE deploying the Worker.
# Upload tiny SHA256SUMS serially first so any expired `cf` OAuth access token
# refreshes once in a single process instead of two concurrent uploads racing
# on the same single-use refresh token after the Go compile window.
# Cap upload concurrency (default 2) so simultaneous 50-65 MiB PUTs do not
# saturate the uplink and trigger transient `fetch failed` timeouts.
echo "==> Uploading build-${BUILD_NUM} assets to r2://${BUCKET}/builds/${BUILD_NUM}/ (concurrency=${UPLOAD_CONCURRENCY})..."
r2_put_with_retry "builds/${BUILD_NUM}/SHA256SUMS" "application/octet-stream" "$OUT_DIR/SHA256SUMS" "SHA256SUMS"
UPLOAD_FILES=(
  "$OUT_DIR/hotbed-darwin-arm64"
  "$OUT_DIR/hotbed-guestd-linux-amd64"
  "$OUT_DIR/hotbed-guestd-linux-arm64"
  "$OUT_DIR/hotbed-linux-amd64"
  "$OUT_DIR/hotbed-linux-arm64"
)
upload_pids=()
for f in "${UPLOAD_FILES[@]}"; do
  name="$(basename "$f")"
  r2_put_with_retry "builds/${BUILD_NUM}/${name}" "application/octet-stream" "$f" "$name" &
  upload_pids+=($!)
  if (( ${#upload_pids[@]} >= UPLOAD_CONCURRENCY )); then
    wait "${upload_pids[0]}"
    if (( ${#upload_pids[@]} > 1 )); then
      upload_pids=("${upload_pids[@]:1}")
    else
      upload_pids=()
    fi
  fi
done
for pid in ${upload_pids[@]+"${upload_pids[@]}"}; do
  wait "$pid"
done
echo "==> Uploaded all $((${#UPLOAD_FILES[@]} + 1)) files to r2://${BUCKET}/builds/${BUILD_NUM}/"

if [[ -n "$UI_BUILD_PID" ]]; then
  echo "==> Waiting for ui/dist build to finish..."
  if ! wait "$UI_BUILD_PID"; then
    UI_BUILD_PID=""
    cat "$UI_BUILD_LOG" >&2
    exit 1
  fi
  UI_BUILD_PID=""
  tail -n 3 "$UI_BUILD_LOG"
fi

# Verify our claim and SHA256SUMS in R2 were not overwritten concurrently
# before deploying cf-controller announcing this build's checksums.
GOT_CLAIM="$(cf r2 objects get --quiet --bucket-name "$BUCKET" --text "builds/${BUILD_NUM}/.claim" 2>/dev/null | tr -d '\r\n' || true)"
if [[ "$GOT_CLAIM" != "$CLAIM_VALUE" ]]; then
  echo "release-local.sh: aborting deploy — r2://${BUCKET}/builds/${BUILD_NUM}/.claim changed concurrently (got '${GOT_CLAIM}', expected '${CLAIM_VALUE}')" >&2
  exit 1
fi
SUMS_CONTENT="$(cat "$OUT_DIR/SHA256SUMS")"
GOT_SUMS="$(cf r2 objects get --quiet --bucket-name "$BUCKET" --text "builds/${BUILD_NUM}/SHA256SUMS" 2>/dev/null || true)"
if [[ "$GOT_SUMS" != "$SUMS_CONTENT" ]]; then
  echo "release-local.sh: aborting deploy — r2://${BUCKET}/builds/${BUILD_NUM}/SHA256SUMS does not match local build" >&2
  exit 1
fi

# 6. Deploy cf-controller with stamped build metadata and deferred DO rollout.
echo "==> Deploying ${WORKER} announcing build-${BUILD_NUM} (${SHORT_SHA})..."
DEPLOY_OUT="${OUT_DIR}/deploy.out"
(
  cd cf-controller
  HOTBED_BUILD_NUMBER="${BUILD_NUM}" \
  HOTBED_GIT_COMMIT="${SHA}" \
  HOTBED_BUILD_SHA256SUMS="${SUMS_CONTENT}" \
    cf deploy --force --tag "build-${BUILD_NUM}" --message "build-${BUILD_NUM} (${SHA})"
) | tee "$DEPLOY_OUT"

# Parse the newly uploaded Version ID directly from `cf deploy` output so we
# never race Cloudflare's eventually-consistent `deployments list` and roll back
# to the previous build.
VID="$(sed -n 's/.*Current Version ID:[[:space:]]*\([0-9a-f-]\{36\}\).*/\1/p' "$DEPLOY_OUT" | tail -n 1)"
if [[ -z "$VID" ]]; then
  VID="$(cf workers deployments list --worker "$WORKER" | jq -r '.deployments[0].versions[0].version_id')"
fi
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

# 7. Wait for deferred DO rollout (edge propagation + max-delay 30s) to report build-${BUILD_NUM}, then upgrade local CLI.
echo "==> Waiting for live controller DO to roll over to build ${BUILD_NUM}..."
NEW_BUILD=""
NEW_VER=""
for _ in $(seq 1 45); do
  NEW_HEALTH="$(curl -fsS -m 15 -H 'Cache-Control: no-cache' "${CONTROLLER_URL%/}/healthz" 2>/dev/null || true)"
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
