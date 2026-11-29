set -euo pipefail
v=1.27.4
case "$(uname -m)" in
  x86_64) arch=amd64 ;;
  aarch64|arm64) arch=arm64 ;;
  *) echo "unsupported arch: $(uname -m)" >&2; exit 1 ;;
esac
dest="$(dirname "$HOTBED_BIN")/go-sdk"
if [ ! -x "$dest/bin/go" ] || [ "$("$dest/bin/go" env GOVERSION 2>/dev/null)" != "go$v" ]; then
  rm -rf "$dest"
  mkdir -p "$dest"
  curl -fsSL "https://go.dev/dl/go${v}.linux-${arch}.tar.gz" | tar -xz --strip-components=1 -C "$dest"
fi
mkdir -p "$HOTBED_BIN"
ln -sf "$dest/bin/go" "$HOTBED_BIN/go"
ln -sf "$dest/bin/gofmt" "$HOTBED_BIN/gofmt"
go version
