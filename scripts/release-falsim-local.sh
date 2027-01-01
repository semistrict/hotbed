#!/usr/bin/env bash
# Publish a Falsim L0 runtime bundle (static falsim binary + vmlinux + initrd)
# and/or a relocatable BPF toolchain tarball (`falsim-bpf-toolchain-linux-<arch>.tar.gz`)
# directly to Hotbed's R2/Worker artifact store (/artifacts/falsim/<tag>/<asset>)
# and print (or apply) the `hotbed config set` payload for `system.falsim*`.
#
# Usage:
#   scripts/release-falsim-local.sh --tarball falsim-x86_64-linux.tar.gz [--bpf-toolchain falsim-bpf-toolchain-linux-amd64.tar.gz] --tag v0.11.0 [--apply]
#   scripts/release-falsim-local.sh --bpf-toolchain falsim-bpf-toolchain-linux-amd64.tar.gz [--tag v0.11.0] [--apply]
#   scripts/release-falsim-local.sh --repo ~/src/falsim [--ref origin/main] [--bpf-toolchain PATH] [--tag falsim-<short8>] [--apply]
set -euo pipefail

HOTBED_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
UPLOAD_SCRIPT="${HOTBED_ROOT}/scripts/upload-artifact.sh"

REPO=""
REF=""
TARBALL=""
BPF_TOOLCHAIN=""
TAG=""
ARCH="amd64"
APPLY_CONFIG=0

while [[ $# -gt 0 ]]; do
  case "$1" in
    --repo) REPO="${2:?}"; shift 2 ;;
    --ref) REF="${2:?}"; shift 2 ;;
    --tarball) TARBALL="${2:?}"; shift 2 ;;
    --bpf-toolchain) BPF_TOOLCHAIN="${2:?}"; shift 2 ;;
    --tag) TAG="${2:?}"; shift 2 ;;
    --arch) ARCH="${2:?}"; shift 2 ;;
    --apply) APPLY_CONFIG=1; shift ;;
    -h|--help) sed -n '2,11p' "$0"; exit 0 ;;
    *) echo "release-falsim-local.sh: unknown option: $1" >&2; exit 2 ;;
  esac
done

sha256_file() {
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "$1" | awk '{print $1}'
  else
    shasum -a 256 "$1" | awk '{print $1}'
  fi
}

OUT_DIR="$(mktemp -d)"
TEMP_WT=""
cleanup() {
  if [[ -n "$TEMP_WT" && -d "$TEMP_WT" ]]; then
    git -C "$REPO" worktree remove --force "$TEMP_WT" >/dev/null 2>&1 || rm -rf "$TEMP_WT"
  fi
  rm -rf "$OUT_DIR"
}
trap cleanup EXIT

HAS_RUNTIME=0
if [[ -n "$TARBALL" ]]; then
  HAS_RUNTIME=1
  [[ -f "$TARBALL" ]] || { echo "tarball not found: $TARBALL" >&2; exit 1; }
  EXTRACT="$OUT_DIR/extract"
  mkdir -p "$EXTRACT"
  tar -xzf "$TARBALL" -C "$EXTRACT"
  # Prefer the actual static executable under libexec/falsim over bin/falsim (which may be a shell launcher).
  BIN="$(find "$EXTRACT" -type f -path '*/libexec/falsim' | head -n 1)"
  if [[ -z "$BIN" ]]; then
    BIN="$(find "$EXTRACT" -type f -path '*/bin/falsim' | head -n 1)"
  fi
  if [[ "$ARCH" == "arm64" ]]; then
    KERNEL="$(find "$EXTRACT" -type f -name Image | head -n 1)"
  else
    KERNEL="$(find "$EXTRACT" -type f -name vmlinux | head -n 1)"
  fi
  INITRD="$(find "$EXTRACT" -type f \( -name initrd -o -name 'initrd.*' \) | head -n 1)"
  [[ -n "$BIN" && -n "$KERNEL" && -n "$INITRD" ]] || {
    echo "tarball missing falsim/kernel/initrd (found bin=$BIN kernel=$KERNEL initrd=$INITRD)" >&2
    exit 1
  }
  cp -fL "$BIN" "$OUT_DIR/falsim-linux-${ARCH}"
  cp -fL "$KERNEL" "$OUT_DIR/vmlinux-linux-${ARCH}"
  cp -fL "$INITRD" "$OUT_DIR/initrd-linux-${ARCH}"
  TAG="${TAG:-falsim-$(sha256_file "$OUT_DIR/falsim-linux-${ARCH}" | cut -c1-8)}"
elif [[ -n "$REPO" ]]; then
  HAS_RUNTIME=1
  [[ -d "$REPO/.git" || -f "$REPO/.git" ]] || { echo "not a git checkout: $REPO" >&2; exit 1; }
  BUILD_DIR="$REPO"
  if [[ -n "$REF" ]]; then
    SHA="$(git -C "$REPO" rev-parse "${REF}^{commit}")"
    TEMP_WT="${OUT_DIR}/src-wt"
    git -C "$REPO" worktree add --detach "$TEMP_WT" "$SHA" >/dev/null
    BUILD_DIR="$TEMP_WT"
  else
    SHA="$(git -C "$REPO" rev-parse HEAD)"
  fi
  TAG="${TAG:-falsim-${SHA:0:8}}"
  echo "==> Building falsim (${ARCH}) on hotbed from ${BUILD_DIR} (${SHA:0:12})..."
  (
    cd "$BUILD_DIR"
    unset T3CODE_THREAD_ID HOTBED_SESSION
    SESS="$(hotbed session start -p falsim --json | jq -r '.data.session // .data.id // empty')"
    trap '[[ -n "${SESS:-}" ]] && hotbed session end -s "$SESS" >/dev/null 2>&1 || true' EXIT
    hotbed run -s "$SESS" --kind build --arch "$ARCH" --mem 16G --wait 0 --soft-limit 60m \
      --description "Build falsim binary, kernel, and initrd for ${TAG} (${ARCH})" -- bash -euo pipefail -c '
      mkdir -p .local-release-out
      cargo build --release --locked --bin falsim
      cp target/release/falsim .local-release-out/falsim-linux-'"$ARCH"'
      export NIX_CONFIG="extra-experimental-features = nix-command flakes
sandbox = false
substituters = https://cache.nixos.org https://falsim.cachix.org
extra-trusted-public-keys = falsim.cachix.org-1:+n9joRvdEo7M4Yxs7zy2JjxEk2p/MAdKpaCUplkFoDs="
      nix build --no-write-lock-file .#kernel -o .local-release-out/kernel-out
      nix build --no-write-lock-file .#initrd -o .local-release-out/initrd-out
      if [[ "'"$ARCH"'" == "arm64" ]]; then
        KPATH="$(find -L .local-release-out/kernel-out -type f -name Image | head -n 1)"
      else
        KPATH="$(find -L .local-release-out/kernel-out -type f -name vmlinux | head -n 1)"
      fi
      [[ -n "$KPATH" ]] || { echo "missing kernel image for arch '"$ARCH"'" >&2; exit 1; }
      cp -fL "$KPATH" .local-release-out/vmlinux-linux-'"$ARCH"'
      cp -fL "$(find -L .local-release-out/initrd-out -type f \( -name initrd -o -name "initrd.*" \) | head -n 1)" .local-release-out/initrd-linux-'"$ARCH"'
    '
    dl_tmp="$(mktemp -d)"
    hotbed workspace download -s "$SESS" falsim/.local-release-out -o "$dl_tmp"
    for asset in "falsim-linux-${ARCH}" "vmlinux-linux-${ARCH}" "initrd-linux-${ARCH}"; do
      mv "${dl_tmp}/.local-release-out/${asset}" "${OUT_DIR}/${asset}"
    done
    rm -rf "$dl_tmp"
  )
fi

if [[ -n "$BPF_TOOLCHAIN" ]]; then
  [[ -f "$BPF_TOOLCHAIN" ]] || { echo "bpf toolchain tarball not found: $BPF_TOOLCHAIN" >&2; exit 1; }
  TC_LIST="$(tar -tzf "$BPF_TOOLCHAIN")"
  for req in bin/cargo bin/rustc bin/bpf-linker; do
    if ! printf '%s\n' "$TC_LIST" | grep -Eq "(^|/)(\./)?${req}$"; then
      echo "bpf toolchain tarball missing required entry ${req}: $BPF_TOOLCHAIN" >&2
      exit 1
    fi
  done
  BPF_ASSET="falsim-bpf-toolchain-linux-${ARCH}.tar.gz"
  cp -fL "$BPF_TOOLCHAIN" "${OUT_DIR}/${BPF_ASSET}"
  TAG="${TAG:-falsim-bpf-$(sha256_file "${OUT_DIR}/${BPF_ASSET}" | cut -c1-8)}"
fi

if [[ "$HAS_RUNTIME" -eq 0 && -z "$BPF_TOOLCHAIN" ]]; then
  echo "release-falsim-local.sh: pass --tarball PATH, --repo PATH, and/or --bpf-toolchain PATH" >&2
  exit 2
fi

ASSETS=()
if [[ "$HAS_RUNTIME" -eq 1 ]]; then
  ASSETS+=("falsim-linux-${ARCH}" "vmlinux-linux-${ARCH}" "initrd-linux-${ARCH}")
fi
if [[ -n "$BPF_TOOLCHAIN" ]]; then
  ASSETS+=("falsim-bpf-toolchain-linux-${ARCH}.tar.gz")
fi

SUMS_FILE="SHA256SUMS"
if [[ "$HAS_RUNTIME" -eq 0 ]]; then
  SUMS_FILE="SHA256SUMS.bpf-toolchain"
fi

(
  cd "$OUT_DIR"
  for f in "${ASSETS[@]}"; do
    printf '%s  %s\n' "$(sha256_file "$f")" "$f"
  done | sort -k2 > "$SUMS_FILE"
)

echo "==> Uploading ${TAG} artifacts to Cloudflare Worker/R2..."
for f in "${ASSETS[@]}" "$SUMS_FILE"; do
  "$UPLOAD_SCRIPT" "falsim/${TAG}/${f}" "${OUT_DIR}/${f}"
done

sha_of() { awk -v a="$1" '$2 == a { print $1 }' "${OUT_DIR}/${SUMS_FILE}"; }

F_SHA=""
K_SHA=""
I_SHA=""
BPF_SHA=""
if [[ "$HAS_RUNTIME" -eq 1 ]]; then
  F_SHA="$(sha_of "falsim-linux-${ARCH}")"
  K_SHA="$(sha_of "vmlinux-linux-${ARCH}")"
  I_SHA="$(sha_of "initrd-linux-${ARCH}")"
fi
if [[ -n "$BPF_TOOLCHAIN" ]]; then
  BPF_SHA="$(sha_of "falsim-bpf-toolchain-linux-${ARCH}.tar.gz")"
fi

CFG_JSON="$(jq -n \
  --arg tag "$TAG" \
  --arg arch "$ARCH" \
  --arg f_sha "$F_SHA" \
  --arg k_sha "$K_SHA" \
  --arg i_sha "$I_SHA" \
  --arg bpf_sha "$BPF_SHA" \
  '
  def art($name; $sha): {url: "", path: ("/artifacts/falsim/" + $tag + "/" + $name), sha256: $sha, version: $tag};
  {
    system: (
      (if $f_sha != "" then {
        falsim: { ($arch): art("falsim-linux-" + $arch; $f_sha) },
        falsimKernel: { ($arch): art("vmlinux-linux-" + $arch; $k_sha) },
        falsimInitrd: { ($arch): art("initrd-linux-" + $arch; $i_sha) }
      } else {} end)
      + (if $bpf_sha != "" then {
        falsimBpfToolchain: { ($arch): art("falsim-bpf-toolchain-linux-" + $arch + ".tar.gz"; $bpf_sha) }
      } else {} end)
    )
  }')"

if [[ "$APPLY_CONFIG" -eq 1 ]]; then
  printf '%s\n' "$CFG_JSON" | hotbed config set
  echo "==> Applied ${TAG}. Linux workers sync falsim artifacts automatically (or run 'hotbed system upgrade')."
else
  echo "==> Apply with:"
  echo "hotbed config set <<'EOF'"
  printf '%s\n' "$CFG_JSON"
  echo "EOF"
fi
