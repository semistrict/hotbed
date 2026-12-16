#!/usr/bin/env bash
# Exercise the release importer in a scratch tree without contacting R2 or GitHub.
set -euo pipefail
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
mkdir -p "$tmp/scripts" "$tmp/assets/wasm" "$tmp/bin"
cp "$(dirname "$0")/update-cladefs-gc.sh" "$tmp/scripts/"
cd "$tmp"
unset HOTBED_BUILDS_BUCKET
export PATH="$tmp/bin:$PATH"
cat >bin/cf <<'STUB'
#!/usr/bin/env bash
set -eu
[[ $1 == r2 && $2 == objects && $3 == get && $4 == artifacts/cladefs/test/* &&
   $5 == --bucket-name && $6 == hotbed-builds && $7 == --quiet && $# == 7 ]] || exit 2
echo "diagnostic" >&2
cat "${4##*/}"
STUB
printf '#!/bin/sh\nexit 1\n' >bin/curl
chmod +x bin/{cf,curl}
touch assets/{collector.ts,r2-bridge.ts,wasm/gc_wasm.js}
printf '\000asm\377' > assets/wasm/gc_wasm_bg.wasm
archive=cladefs-gc-collector.tar.gz
tar -czf "$archive" -C assets .
shasum -a 256 "$archive" > SHA256SUMS
scripts/update-cladefs-gc.sh test
cmp assets/wasm/gc_wasm_bg.wasm vendor/cladefs-gc/wasm/gc_wasm_bg.wasm
cp -R vendor/cladefs-gc original
echo corrupt >> "$archive"
if scripts/update-cladefs-gc.sh test 2>err; then
  echo "accepted corrupt collector" >&2
  exit 1
fi
grep -q "SHA-256" err
diff -r original vendor/cladefs-gc
