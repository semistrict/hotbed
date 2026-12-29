#!/usr/bin/env bash
# Resolve the exact Cloudflare Worker version UUID uploaded by `cf deploy` for
# a given tag (and optional message), without ever falling back to
# `deployments[0]` (which can lag under eventual consistency and roll back to a
# prior build, #20829).
#
# Usage:
#   scripts/resolve-worker-version.sh \
#     --worker <name> \
#     --tag <build-N> \
#     [--message "<build-N (sha40)>"] \
#     [--deploy-log <path>] \
#     [--attempts <N>] \
#     [--retry-delay <seconds>]
set -euo pipefail

WORKER=""
TAG=""
MESSAGE=""
DEPLOY_LOG=""
ATTEMPTS="${HOTBED_VERSION_LOOKUP_ATTEMPTS:-5}"
RETRY_DELAY="${HOTBED_VERSION_LOOKUP_RETRY_DELAY:-2}"

while [[ $# -gt 0 ]]; do
  case "$1" in
    --worker)
      WORKER="${2:?--worker requires a value}"
      shift 2
      ;;
    --tag)
      TAG="${2:?--tag requires a value}"
      shift 2
      ;;
    --message)
      MESSAGE="${2:?--message requires a value}"
      shift 2
      ;;
    --deploy-log)
      DEPLOY_LOG="${2:?--deploy-log requires a value}"
      shift 2
      ;;
    --attempts)
      ATTEMPTS="${2:?--attempts requires a value}"
      shift 2
      ;;
    --retry-delay)
      RETRY_DELAY="${2:?--retry-delay requires a value}"
      shift 2
      ;;
    -h|--help)
      sed -n '2,15p' "$0"
      exit 0
      ;;
    *)
      echo "resolve-worker-version.sh: unknown option: $1" >&2
      exit 2
      ;;
  esac
done

if [[ -z "$WORKER" || -z "$TAG" ]]; then
  echo "resolve-worker-version.sh: --worker and --tag are required" >&2
  exit 2
fi

is_uuid() {
  [[ "$1" =~ ^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$ ]]
}

# 1. Prefer the exact Version ID emitted by `cf deploy` (captured with 2>&1,
# stripping CRLF and ANSI escape sequences / box formatting).
if [[ -n "$DEPLOY_LOG" && -f "$DEPLOY_LOG" ]]; then
  VID="$(
    LC_ALL=C tr -d '\r' < "$DEPLOY_LOG" \
      | LC_ALL=C sed -E $'s/\x1b\\[[0-9;?]*[ -/]*[@-~]//g' \
      | LC_ALL=C sed -n -E 's/.*Current Version ID:[[:space:]]*([0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}).*/\1/p' \
      | tail -n 1 || true
  )"
  if is_uuid "$VID"; then
    printf '%s\n' "$VID"
    exit 0
  fi
fi

# 2. Fallback: look up the version explicitly matching our tag (and message when
# provided) in `cf workers versions list`. Never fall back to `deployments[0]`.
attempt=1
while (( attempt <= ATTEMPTS )); do
  raw="$(cf workers versions list --worker "$WORKER" --quiet --per-page 20 2>/dev/null || true)"
  if [[ -n "$raw" ]]; then
    VID="$(
      printf '%s' "$raw" | jq -r --arg tag "$TAG" --arg msg "$MESSAGE" '
        (if type == "array" then . else (.result // .items // .versions // []) end)
        | map(
            select(
              (.annotations["workers/tag"] // "") == $tag
              and ($msg == "" or (.annotations["workers/message"] // "") == $msg)
            )
          )
        | .[0].id // empty
      ' 2>/dev/null || true
    )"
    if is_uuid "$VID"; then
      printf '%s\n' "$VID"
      exit 0
    fi
  fi
  if (( attempt < ATTEMPTS )); then
    sleep "$RETRY_DELAY"
  fi
  attempt=$((attempt + 1))
done

echo "resolve-worker-version.sh: failed to resolve version_id for worker=${WORKER} tag=${TAG}${MESSAGE:+ message=\"${MESSAGE}\"}" >&2
exit 1
