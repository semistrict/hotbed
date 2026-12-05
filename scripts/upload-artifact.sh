#!/usr/bin/env bash
# Upload a managed artifact file of any size to the hotbed Cloudflare Worker's
# R2-backed /artifacts/{key} endpoint using single-shot PUT (<= 64 MiB) or R2
# multipart upload (> 64 MiB, 50 MiB parts).
#
# Usage:
#   scripts/upload-artifact.sh <artifact-key> <local-file>
#
# Example:
#   scripts/upload-artifact.sh cladefs/cladefs-a880968f/machined-linux-amd64 ./machined-linux-amd64
set -euo pipefail

KEY="${1:?usage: upload-artifact.sh <artifact-key> <local-file>}"
FILE="${2:?usage: upload-artifact.sh <artifact-key> <local-file>}"

if [[ ! -f "$FILE" ]]; then
  echo "upload-artifact.sh: file not found: $FILE" >&2
  exit 1
fi

KEY="${KEY#/}"
KEY="${KEY#artifacts/}"

for cmd in curl jq; do
  if ! command -v "$cmd" >/dev/null 2>&1; then
    echo "upload-artifact.sh: required command not found: $cmd" >&2
    exit 1
  fi
done

CTRL="${HOTBED_CONTROLLER:-}"
TOKEN="${HOTBED_TOKEN:-}"

if [[ -z "$TOKEN" || -z "$CTRL" ]]; then
  # Refresh any expiring WorkOS JWT before reading ~/.hotbed/auth.json.
  if command -v hotbed >/dev/null 2>&1; then
    hotbed nodes >/dev/null 2>&1 || true
  fi
  AUTH_FILE="${HOME}/.hotbed/auth.json"
  if [[ -f "$AUTH_FILE" ]]; then
    if [[ -z "$CTRL" ]]; then
      CTRL="$(jq -r '.defaultController // empty' "$AUTH_FILE")"
    fi
    if [[ -z "$TOKEN" && -n "$CTRL" ]]; then
      TOKEN="$(jq -r --arg c "$CTRL" '.controllers[$c].accessToken // empty' "$AUTH_FILE")"
    fi
  fi
  if [[ -z "$TOKEN" && -f "${HOME}/.hotbed/token" ]]; then
    TOKEN="$(tr -d '[:space:]' < "${HOME}/.hotbed/token")"
  fi
fi

CTRL="${CTRL:-https://hotbed.semistrict.com}"
CTRL="${CTRL%/}"
if [[ -z "$TOKEN" ]]; then
  echo "upload-artifact.sh: no auth token found (run 'hotbed login' or set HOTBED_TOKEN)" >&2
  exit 1
fi

SIZE="$(wc -c < "$FILE" | tr -d '[:space:]')"
# 64 MiB single-PUT threshold; 50 MiB multipart chunks stay safely under Cloudflare's 100 MiB per-request limit.
SINGLE_LIMIT=$((64 * 1024 * 1024))
PART_SIZE=$((50 * 1024 * 1024))
URL="${CTRL}/artifacts/${KEY}"

if (( SIZE <= SINGLE_LIMIT )); then
  curl -fsS -X PUT \
    -H "Authorization: Bearer ${TOKEN}" \
    -H "Content-Type: application/octet-stream" \
    --data-binary "@${FILE}" \
    "$URL" >/dev/null
  echo "uploaded ${KEY} (${SIZE} bytes, single PUT)"
  exit 0
fi

# Multipart upload for large artifacts (> 64 MiB, e.g. machined-linux-amd64).
START_RES="$(curl -fsS -X POST -H "Authorization: Bearer ${TOKEN}" "${URL}?uploads")"
UPLOAD_ID="$(printf '%s' "$START_RES" | jq -r '.uploadId // empty')"
if [[ -z "$UPLOAD_ID" ]]; then
  echo "upload-artifact.sh: failed to start multipart upload: ${START_RES}" >&2
  exit 1
fi

TMP_DIR="$(mktemp -d)"
ABORT_ON_EXIT=1
cleanup() {
  rm -rf "$TMP_DIR"
  if [[ "$ABORT_ON_EXIT" -eq 1 ]]; then
    curl -fsS -X DELETE -H "Authorization: Bearer ${TOKEN}" \
      "${URL}?uploadId=${UPLOAD_ID}" >/dev/null 2>&1 || true
  fi
}
trap cleanup EXIT

PARTS_JSON="[]"
PART_NUM=1
OFFSET=0
while (( OFFSET < SIZE )); do
  PART_FILE="${TMP_DIR}/part-${PART_NUM}"
  # Slice 50 MiB chunk using 1 MiB blocks for portability across macOS/Linux dd.
  SKIP_MB=$((OFFSET / (1024 * 1024)))
  dd if="$FILE" of="$PART_FILE" bs=1048576 skip="$SKIP_MB" count=50 status=none
  PART_RES="$(curl -fsS -X PUT \
    -H "Authorization: Bearer ${TOKEN}" \
    -H "Content-Type: application/octet-stream" \
    --data-binary "@${PART_FILE}" \
    "${URL}?uploadId=${UPLOAD_ID}&partNumber=${PART_NUM}")"
  ETAG="$(printf '%s' "$PART_RES" | jq -r '.etag // empty')"
  if [[ -z "$ETAG" ]]; then
    echo "upload-artifact.sh: part ${PART_NUM} upload failed: ${PART_RES}" >&2
    exit 1
  fi
  PARTS_JSON="$(printf '%s' "$PARTS_JSON" | jq -c --argjson n "$PART_NUM" --arg e "$ETAG" '. + [{partNumber: $n, etag: $e}]')"
  rm -f "$PART_FILE"
  OFFSET=$((OFFSET + PART_SIZE))
  PART_NUM=$((PART_NUM + 1))
done

COMPLETE_BODY="$(jq -nc --argjson parts "$PARTS_JSON" '{parts: $parts}')"
COMPLETE_RES="$(curl -fsS -X POST \
  -H "Authorization: Bearer ${TOKEN}" \
  -H "Content-Type: application/json" \
  --data-binary "$COMPLETE_BODY" \
  "${URL}?uploadId=${UPLOAD_ID}")"
GOT_SIZE="$(printf '%s' "$COMPLETE_RES" | jq -r '.size // 0')"
if [[ "$GOT_SIZE" != "$SIZE" ]]; then
  echo "upload-artifact.sh: completed size ${GOT_SIZE} != local size ${SIZE}" >&2
  exit 1
fi
ABORT_ON_EXIT=0
echo "uploaded ${KEY} (${SIZE} bytes, $((PART_NUM - 1)) parts)"
