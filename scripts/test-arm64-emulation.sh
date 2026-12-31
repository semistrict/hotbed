#!/usr/bin/env bash
# Run inside a disposable Hotbed amd64 VM with the project Go toolchain.
set -euo pipefail
[[ $(uname -m) == x86_64 && -x /run/hotbed-tools/hotbed-guestd ]]
guest=$(mktemp)
CGO_ENABLED=0 go build -o "$guest" ./cmd/hotbed-guestd
repo=$(mktemp -d /work/arm-test-XXXXXX)
cd "$repo"
git init -q
mkdir -p .hotbed/steps
cat >.hotbed/steps/10-check.sh <<'STEP'
test "$(uname -m)" = aarch64
echo 'CHECKED=arm64' > "$HOTBED_ENV_DIR/checked.env"
STEP
echo target > .gitignore
echo native > target
echo 'int main(void) {return 0;}' > main.c
git add .
git -c user.name=Test -c user.email=test@example.org commit -qm snapshot
arm=("$guest" --emulate-arm64)
"${arm[@]}" run bash -ec '
    test "$CHECKED" = arm64
    test "$1" = "one literal * argument"
    test ! -e target
    test "$(uname -m)" = aarch64
    test "$(go env GOARCH)" = arm64
    test "$(node -p process.arch)" = arm64
    rustc -vV | grep -Fx "host: aarch64-unknown-linux-gnu"
    sudo -n id -u | grep -Fx 0
    gcc main.c -o target
    readelf -h target | grep AArch64
    ./target
' bash 'one literal * argument'
test "$(cat target)" = native
"${arm[@]}" reuse ./target
status=0
"${arm[@]}" reuse bash -c 'exit 42' || status=$?
test "$status" = 42
cd /work
export HOTBED_CI_JOB_SPEC
HOTBED_CI_JOB_SPEC=$(python3 - <<'PY'
import base64, json
spec = {"run_id":"smoke", "job_id":"arm", "job_key":"arm", "work_dir":"/work/ci-test",
        "workflow_yaml":"""name: ARM
on: push
jobs:
  arm:
    runs-on: hotbed-emulated-arm64
    steps:
      - run: |
          test "$RUNNER_ARCH" = ARM64
          test "${{ runner.arch }}" = ARM64
          test "$(uname -m)" = aarch64
"""}
print(base64.b64encode(json.dumps(spec).encode()).decode())
PY
)
"${arm[@]}" ci
