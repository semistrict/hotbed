#!/usr/bin/env bash
# Build and publish a cladefs release directly to Hotbed's R2/Worker artifact
# store (/artifacts/cladefs/<tag>/<asset>) without waiting for GitHub Actions.
#
# By default, builds machined + cladefsd for Linux amd64 (via hotbed run on the
# fleet) and machined + machined-vm for macOS arm64 (locally on Apple Silicon),
# while reusing unchanged heavy artifacts (firecracker, guest kernels, gc
# collector) from --reuse-from TAG (or rebuilding them when requested).
#
# Usage:
#   scripts/release-cladefs-local.sh [options]
#
# Options:
#   --repo PATH         Path to cladefs git checkout (default: ~/src/cladefs)
#   --tag TAG           Release tag (default: cladefs-<short8 of HEAD>)
#   --reuse-from TAG    Copy unchanged assets from an existing R2/GitHub release TAG
#   --with-firecracker  Rebuild firecracker-linux-amd64 instead of reusing
#   --with-kernels      Rebuild Linux guest kernels instead of reusing
#   --with-gc           Rebuild cladefs-gc-collector.tar.gz instead of reusing
#   --skip-macos        Skip building darwin-arm64 machined/machined-vm
#   --apply             Apply hotbed config set pointing Linux nodes at /artifacts/cladefs/<tag>/...
set -euo pipefail

HOTBED_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
UPLOAD_SCRIPT="${HOTBED_ROOT}/scripts/upload-artifact.sh"

REPO="${HOME}/src/cladefs"
TAG=""
REUSE_FROM=""
WITH_FIRECRACKER=0
WITH_KERNELS=0
WITH_GC=0
SKIP_MACOS=0
APPLY_CONFIG=0

while [[ $# -gt 0 ]]; do
  case "$1" in
    --repo) REPO="${2:?}"; shift 2 ;;
    --tag) TAG="${2:?}"; shift 2 ;;
    --reuse-from) REUSE_FROM="${2:?}"; shift 2 ;;
    --with-firecracker) WITH_FIRECRACKER=1; shift ;;
    --with-kernels) WITH_KERNELS=1; shift ;;
    --with-gc) WITH_GC=1; shift ;;
    --skip-macos) SKIP_MACOS=1; shift ;;
    --apply) APPLY_CONFIG=1; shift ;;
    -h|--help) sed -n '2,22p' "$0"; exit 0 ;;
    *) echo "release-cladefs-local.sh: unknown option: $1" >&2; exit 2 ;;
  esac
done

if [[ ! -d "$REPO/.git" && ! -f "$REPO/.git" ]]; then
  echo "release-cladefs-local.sh: not a git checkout: $REPO" >&2
  exit 1
fi

SHA="$(git -C "$REPO" rev-parse HEAD)"
SHORT8="${SHA:0:8}"
TAG="${TAG:-cladefs-${SHORT8}}"

sha256_file() {
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "$1" | awk '{print $1}'
  else
    shasum -a 256 "$1" | awk '{print $1}'
  fi
}

OUT_DIR="$(mktemp -d)"
trap 'rm -rf "$OUT_DIR"' EXIT

echo "==> Local cladefs release: ${TAG} (commit ${SHA:0:12})"

# 1. Optionally copy unchanged artifacts from --reuse-from (R2 first, GitHub fallback).
reuse_asset() {
  local name="$1"
  if [[ -z "$REUSE_FROM" ]]; then
    return 1
  fi
  local dst="${OUT_DIR}/${name}"
  local ctrl="${HOTBED_CONTROLLER:-https://hotbed.semistrict.com}"
  ctrl="${ctrl%/}"
  local tok="${HOTBED_TOKEN:-}"
  if [[ -z "$tok" ]] && command -v hotbed >/dev/null 2>&1; then
    tok="$(HOTBED_CONTROLLER="$ctrl" hotbed token --jq .token 2>/dev/null || true)"
  fi
  if [[ -z "$tok" && -f "${HOME}/.hotbed/token" ]]; then
    tok="$(tr -d '[:space:]' < "${HOME}/.hotbed/token")"
  fi
  if [[ -n "$tok" ]] && curl -fsSL -H "Authorization: Bearer ${tok}" "${ctrl}/artifacts/cladefs/${REUSE_FROM}/${name}" -o "$dst" 2>/dev/null; then
    echo "    reused ${name} from R2 (${REUSE_FROM})"
    return 0
  fi
  if curl -fsSL "https://github.com/semistrict/cladefs/releases/download/${REUSE_FROM}/${name}" -o "$dst" 2>/dev/null; then
    echo "    reused ${name} from GitHub (${REUSE_FROM})"
    return 0
  fi
  rm -f "$dst"
  return 1
}

# 2. Build Linux amd64 musl binaries (and optional firecracker / kernel / gc) on hotbed amd64.
echo "==> Building Linux amd64 musl binaries on hotbed..."
BUILD_CMD="set -euo pipefail
mkdir -p .local-release-out
scripts/build-musl.sh --target x86_64-unknown-linux-musl --out .local-release-out/musl
cp .local-release-out/musl/cladefsd .local-release-out/cladefsd-linux-amd64
cp .local-release-out/musl/machined .local-release-out/machined-linux-amd64"

if [[ "$WITH_FIRECRACKER" -eq 1 ]]; then
  BUILD_CMD+="
musl=x86_64-unknown-linux-musl
env CFLAGS_x86_64_unknown_linux_musl='-idirafter /usr/include -idirafter /usr/include/x86_64-linux-gnu' \\
  scripts/firecracker-cargo.sh build --release -p firecracker --features cladefs --target \$musl
fc_bin=target/firecracker/build/cargo_target/\$musl/release/firecracker
[[ -x \$fc_bin ]] || fc_bin=target/firecracker/\$musl/release/firecracker
cp \"\$fc_bin\" .local-release-out/firecracker-linux-amd64"
fi

if [[ "$WITH_KERNELS" -eq 1 ]]; then
  BUILD_CMD+="
work=\$(mktemp -d)
img=\$(CLADEFS_GUEST_KERNEL_WORK=\"\$work\" scripts/build-guest-kernel.sh x86_64 | tail -n 1)
cp \"\$img\" .local-release-out/vmlinux-linux-amd64
rm -rf \"\$work\""
fi

if [[ "$WITH_GC" -eq 1 ]]; then
  BUILD_CMD+="
pkg=\$(mktemp -d)
workers/cladefs-gc/scripts/wasm.sh \"\$pkg/wasm\"
cp workers/cladefs-gc/src/collector.ts workers/cladefs-gc/src/r2-bridge.ts \"\$pkg/\"
tar -czf .local-release-out/cladefs-gc-collector.tar.gz --sort=name --owner=0 --group=0 --numeric-owner \\
  --mtime=\"@\$(git log -1 --format=%ct)\" -C \"\$pkg\" .
rm -rf \"\$pkg\""
fi

(
  cd "$REPO"
  unset T3CODE_THREAD_ID HOTBED_SESSION
  SESS="$(hotbed session start -p cladefs --json | jq -r '.data.session // .data.id // empty')"
  trap '[[ -n "${SESS:-}" ]] && hotbed session end -s "$SESS" >/dev/null 2>&1 || true' EXIT
  # Release builds (Bazel musl + Firecracker + kernel + WASM) need real CPU/RAM;
  # requesting --mem 16G excludes small 8 GiB nodes where Bazel throttles to
  # --jobs=2 and runs past the soft limit.
  hotbed run -s "$SESS" --kind build --arch amd64 --mem 16G --wait 0 --soft-limit 90m -- bash -c "$BUILD_CMD"
  dl_tmp="$(mktemp -d)"
  hotbed workspace download -s "$SESS" cladefs/.local-release-out -o "$dl_tmp"
  for asset in cladefsd-linux-amd64 machined-linux-amd64 firecracker-linux-amd64 vmlinux-linux-amd64 cladefs-gc-collector.tar.gz; do
    if [[ -f "${dl_tmp}/.local-release-out/${asset}" ]]; then
      mv "${dl_tmp}/.local-release-out/${asset}" "${OUT_DIR}/${asset}"
    fi
  done
  rm -rf "$dl_tmp"
)

# 3. Build macOS darwin-arm64 machined + machined-vm locally on Apple Silicon.
if [[ "$SKIP_MACOS" -eq 0 && "$(uname -s)" == "Darwin" && "$(uname -m)" == "arm64" ]]; then
  echo "==> Building darwin-arm64 machined + machined-vm locally..."
  (
    cd "$REPO"
    if [[ ! -f vendor/firecracker/src/seccompiler/Cargo.toml ]]; then
      git submodule update --init --recursive vendor/firecracker
    fi
    cargo build --release -p machined --bins
    for bin in machined machined-vm; do
      codesign -d --entitlements - "target/release/${bin}" 2>&1 | grep -q com.apple.security.hypervisor
      cp "target/release/${bin}" "${OUT_DIR}/${bin}-darwin-arm64"
    done
  )
fi

# 4. Reuse any missing unchanged artifacts if --reuse-from was provided.
for asset in \
  firecracker-linux-amd64 firecracker-linux-arm64 \
  vmlinux-linux-amd64 Image-linux-arm64 \
  cladefsd-linux-arm64 machined-linux-arm64 \
  machined-darwin-arm64 machined-vm-darwin-arm64 \
  cladefs-gc-collector.tar.gz; do
  if [[ ! -f "${OUT_DIR}/${asset}" ]]; then
    reuse_asset "$asset" || true
  fi
done

# 5. Generate SHA256SUMS and upload everything to Cloudflare Worker/R2.
(
  cd "$OUT_DIR"
  for f in *; do
    [[ -f "$f" && "$f" != "SHA256SUMS" ]] || continue
    printf '%s  %s\n' "$(sha256_file "$f")" "$f"
  done | sort -k2 > SHA256SUMS
)

echo "==> Uploading ${TAG} artifacts to Cloudflare Worker/R2..."
for f in "$OUT_DIR"/*; do
  name="$(basename "$f")"
  "$UPLOAD_SCRIPT" "cladefs/${TAG}/${name}" "$f"
done

echo "==> SHA256SUMS for ${TAG}:"
cat "${OUT_DIR}/SHA256SUMS"

sha_of() {
  awk -v a="$1" '$2 == a { print $1 }' "${OUT_DIR}/SHA256SUMS"
}

# Print pinned.go snippet if macOS assets are present.
M_DARWIN="$(sha_of machined-darwin-arm64)"
H_DARWIN="$(sha_of machined-vm-darwin-arm64)"
K_ARM64="$(sha_of Image-linux-arm64)"
if [[ -n "$M_DARWIN" && -n "$H_DARWIN" && -n "$K_ARM64" ]]; then
  cat <<EOF

==> internal/macworker/pinned.go snippet:
var Pinned = Release{
	Tag:      "${TAG}",
	Machined: Asset{Name: "machined-darwin-arm64", SHA256: "${M_DARWIN}"},
	Helper:   Asset{Name: "machined-vm-darwin-arm64", SHA256: "${H_DARWIN}"},
	Kernel:   Asset{Name: "Image-linux-arm64", SHA256: "${K_ARM64}"},
}
EOF
fi

# Build hotbed config set payload pointing exclusively at Worker /artifacts/cladefs/<tag>/... (no GitHub!).
CFG_JSON="$(jq -n \
  --arg tag "$TAG" \
  --arg c_amd64 "$(sha_of machined-linux-amd64)" \
  --arg c_arm64 "$(sha_of machined-linux-arm64)" \
  --arg f_amd64 "$(sha_of firecracker-linux-amd64)" \
  --arg f_arm64 "$(sha_of firecracker-linux-arm64)" \
  --arg k_amd64 "$(sha_of vmlinux-linux-amd64)" \
  --arg k_arm64 "$(sha_of Image-linux-arm64)" \
  '
  def art($name; $sha): if $sha == "" then empty else {url: "", path: ("/artifacts/cladefs/" + $tag + "/" + $name), sha256: $sha, version: $tag} end;
  {
    vm: {
      kernels: (
        {}
        | (if $k_amd64 != "" then .amd64 = art("vmlinux-linux-amd64"; $k_amd64) else . end)
        | (if $k_arm64 != "" then .arm64 = art("Image-linux-arm64"; $k_arm64) else . end)
      )
    },
    system: {
      cladefsd: (
        {}
        | (if $c_amd64 != "" then .amd64 = art("machined-linux-amd64"; $c_amd64) else . end)
        | (if $c_arm64 != "" then .arm64 = art("machined-linux-arm64"; $c_arm64) else . end)
      ),
      firecracker: (
        {}
        | (if $f_amd64 != "" then .amd64 = art("firecracker-linux-amd64"; $f_amd64) else . end)
        | (if $f_arm64 != "" then .arm64 = art("firecracker-linux-arm64"; $f_arm64) else . end)
      )
    }
  }')"

if [[ "$APPLY_CONFIG" -eq 1 ]]; then
  echo "==> Applying hotbed config set..."
  printf '%s\n' "$CFG_JSON" | hotbed config set
  echo "==> Run 'hotbed system upgrade' to roll out ${TAG} to Linux nodes."
else
  echo ""
  echo "==> Apply with:"
  echo "hotbed config set <<'EOF'"
  printf '%s\n' "$CFG_JSON"
  echo "EOF"
fi
