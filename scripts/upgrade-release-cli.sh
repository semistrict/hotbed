#!/usr/bin/env bash
# Verify the executable the caller actually uses, including through PATH
# wrappers. A worker can install this file before it is safe to restart.
set -euo pipefail
target="${1:?expected release build number}"

cli_build() {
  hotbed version --json | jq -er '.data.build | numbers'
}

current="$(cli_build)"
if (( current >= target )); then
  hotbed version
  exit 0
fi

if output="$(hotbed upgrade 2>&1)"; then
  printf '%s\n' "$output"
  current="$(cli_build)"
else
  status=$?
  # Only a lock denial for the running service's own executable can be
  # resolved by its automatic installer. Never elevate or chmod the lock.
  worker=""
  if command -v systemctl >/dev/null && systemctl is-active --quiet hotbed-worker.service; then
    worker="$(systemctl show hotbed-worker.service -p ExecStart --value |
      sed -n 's/^{ path=\([^ ;]*\) ;.*/\1/p' || true)"
  fi
  if [[ -z "$worker" || "$output" != *"open $worker.upgrade.lock: permission denied"* ]]; then
    printf '%s\n' "$output" >&2
    exit "$status"
  fi
  echo "==> Waiting for hotbed-worker to install CLI build $target..."
  for ((attempt=0; attempt<45; attempt++)); do
    current="$(cli_build)"
    if (( current >= target )); then
      break
    fi
    sleep 2
  done
  if (( current < target )); then
    printf '%s\n' "$output" >&2
  fi
fi

if (( current < target )); then
  echo "release-local.sh: local CLI is still build $current, expected at least $target" >&2
  exit 1
fi
hotbed version
