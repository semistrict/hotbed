#!/usr/bin/env bash
# Vendors the bucket collector of cladefs release TAG (its cladefs-gc-collector.tar.gz: the
# collector as a library, its R2 bridge and its wasm) into vendor/cladefs-gc, which the controller
# embeds (src/collector.ts), checked against the release's SHA256SUMS, and records the tag and the
# archive's SHA-256 in vendor/cladefs-gc/RELEASE. Take the release the fleet's cladefs is from: the
# collector must read the bucket layout the nodes write.
#
#   scripts/update-cladefs-gc.sh TAG
set -euo pipefail

tag=${1:?usage: update-cladefs-gc.sh TAG (a cladefs release, such as cladefs-1a2b3c4d)}
dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)/vendor/cladefs-gc"
bucket="${HOTBED_BUILDS_BUCKET:-hotbed-builds}"
base="https://github.com/semistrict/cladefs/releases/download/$tag"
asset=cladefs-gc-collector.tar.gz

tmp=$(mktemp -d)
trap 'rm -r "$tmp"' EXIT

fetch_asset() {
  local name=$1 dst=$2
  if command -v cf >/dev/null 2>&1; then
    if cf r2 objects get "artifacts/cladefs/$tag/$name" --bucket-name "$bucket" --output "$dst" >/dev/null 2>&1; then
      return 0
    fi
  fi
  curl -fsSL "$base/$name" -o "$dst"
}

fetch_asset "$asset" "$tmp/$asset"
fetch_asset SHA256SUMS "$tmp/SHA256SUMS"
want=$(awk -v a="$asset" '$2 == a { print $1 }' "$tmp/SHA256SUMS")
have=$(shasum -a 256 "$tmp/$asset" | awk '{ print $1 }')
if [[ -z $want ]]; then
  echo "update-cladefs-gc.sh: release $tag's SHA256SUMS names no $asset" >&2
  exit 1
fi
if [[ $want != "$have" ]]; then
  echo "update-cladefs-gc.sh: $asset's SHA-256 is $have, release $tag's SHA256SUMS says $want" >&2
  exit 1
fi

mkdir "$tmp/out"
tar -xzf "$tmp/$asset" -C "$tmp/out"
for f in collector.ts r2-bridge.ts wasm/gc_wasm.js wasm/gc_wasm_bg.wasm; do
  [[ -f $tmp/out/$f ]] || { echo "update-cladefs-gc.sh: $asset holds no $f" >&2; exit 1; }
done
printf '%s %s\n' "$tag" "$have" > "$tmp/out/RELEASE"
if [[ -d $dir ]]; then
  rm -r "$dir"
fi
mkdir -p "$(dirname "$dir")"
mv "$tmp/out" "$dir"
echo "vendor/cladefs-gc: $tag ($have)"
