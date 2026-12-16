#!/usr/bin/env bash
# Run inside the Hotbed project workspace with its pinned Go toolchain.
set -euo pipefail
step=$(realpath "$(dirname "$0")/../steps/30-go-build.sh")
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
cd "$tmp"
export GOWORK=off
go mod init "example.org/$(basename "$tmp")"
echo 'package main; func main() {}' > warm_main.go
echo 'package main; import "testing"; func TestWarm(t *testing.T) { main() }' > warm_test.go

GOFLAGS=-x bash "$step" 2>setup.log || { tail setup.log; exit 1; }
if grep -q '/link ' setup.log; then
  echo 'setup linked an executable' >&2
  exit 1
fi
# The unique module path ensures an earlier run cannot have warmed our test.
go test -x -count=1 ./... 2>test.log || { tail test.log; exit 1; }
if grep -E '/compile .*warm_(main|test)\.go' test.log; then
  echo 'setup left package or test sources uncompiled' >&2
  exit 1
fi
