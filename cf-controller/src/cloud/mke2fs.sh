# Keep the release and kernel.org SHA-256 in sync with CladeFS's
# .github/actions/e2fsprogs/build.sh. Ubuntu 24.04 ships 1.47.0, which
# interprets the "-" in mke2fs -d - as a directory name, not a tar stream.
set -euo pipefail
dest=${1:?missing private tool directory}
version=1.47.4
sha256=fd5bf388cbdbe006a3d3b318d983b2948382440acc85a87f1e7d108653e8db0b
work=$(mktemp -d)
trap 'rm -rf -- "$work"' EXIT
cd "$work"
curl -fsSL --retry 7 --retry-all-errors --retry-max-time 180 --connect-timeout 15 --max-time 120 \
  -o source.tar.xz "https://mirrors.edge.kernel.org/pub/linux/kernel/people/tytso/e2fsprogs/v$version/e2fsprogs-$version.tar.xz"
echo "$sha256  source.tar.xz" | sha256sum -c -
tar -xJf source.tar.xz
cd "e2fsprogs-$version"
./configure --prefix=/usr --sysconfdir=/etc --disable-nls --disable-fuse2fs --disable-uuidd \
  --without-udev-rules-dir --without-crond-dir --without-systemd-unit-dir
grep -q '^#define CONFIG_DLOPEN_LIBARCHIVE 1' lib/config.h ||
  { echo "mke2fs needs libarchive-dev and pkg-config for tar import" >&2; exit 1; }
make -s -j4
# Install just the formatter, without replacing the host's filesystem tools.
install -D -m 0755 misc/mke2fs "$dest/mke2fs"
cd "$work"
export PATH="$dest:$PATH"
mke2fs -V
# Verify runtime libarchive loading and actual contents. No mounts or loop devices.
echo hotbed > probe
truncate -s 8M disk.img
tar -cf - probe | mke2fs -q -F -t ext4 -d - disk.img ||
  { echo "mke2fs -d - failed: check runtime libarchive support" >&2; exit 1; }
[[ $(debugfs -R 'cat /probe' disk.img) == hotbed ]] ||
  { echo "mke2fs -d - did not import the probe file" >&2; exit 1; }
