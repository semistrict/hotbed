set -euo pipefail
# Node 24 and pnpm 10.34.0 for cf-controller/ and ui/ (matches .github/workflows/build.yml).
v=24.22.3
pnpm_v=10.34.0
case $(uname -m) in x86_64) arch=x64 ;; aarch64) arch=arm64 ;; *) echo "no node for $(uname -m)" >&2; exit 1 ;; esac
dir=$XDG_DATA_HOME/node-v$v-$arch
if [ ! -x "$dir/bin/node" ]; then
  rm -rf "$dir.part"
  mkdir -p "$dir.part"
  curl -sSfL "https://nodejs.org/dist/v$v/node-v$v-linux-$arch.tar.xz" | tar -xJ -C "$dir.part" --strip-components=1
  rm -rf "$dir"
  mv "$dir.part" "$dir"
fi
mkdir -p "$HOTBED_BIN"
for tool in node npm npx corepack; do ln -sf "$dir/bin/$tool" "$HOTBED_BIN/$tool"; done
COREPACK_ENABLE_DOWNLOAD_PROMPT=0 corepack enable --install-directory "$HOTBED_BIN" pnpm
COREPACK_ENABLE_DOWNLOAD_PROMPT=0 corepack prepare "pnpm@${pnpm_v}" --activate
node --version
pnpm --version
