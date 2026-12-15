package baseimage

import (
	"fmt"
	"strings"
)

const (
	// Ubuntu2404Image is the pinned multi-arch (amd64 + arm64) Ubuntu 24.04 LTS
	// OCI image on Public ECR, used for GitHub Actions-compatible ubuntu-24.04
	// runner workspaces.
	Ubuntu2404Image = "public.ecr.aws/ubuntu/ubuntu:24.04@sha256:47c04d48ae8c618d8f6835ffb0bfd4305c5e096786c7da7bdd1828f02063d7f4"

	// RunnerBaseImageUbuntu2404 is the CreateWorkspaceRequest.base_image preset
	// name for GitHub Actions' ubuntu-24.04 / ubuntu-24.04-arm runner image.
	RunnerBaseImageUbuntu2404 = "ubuntu-24.04"
)

// RunnerSpec resolves a named CreateWorkspaceRequest.base_image preset (such as
// "ubuntu-24.04") into a provisioned baseimage.Spec preserving arch and user
// identity from base.
func RunnerSpec(preset string, base Spec) (Spec, error) {
	switch strings.ToLower(strings.TrimSpace(preset)) {
	case RunnerBaseImageUbuntu2404:
		n := base.Normalized()
		return Spec{
			Image:  Ubuntu2404Image,
			Arch:   n.Arch,
			User:   n.User,
			UID:    n.UID,
			GID:    n.GID,
			Home:   n.Home,
			Script: Ubuntu2404ProvisionScript(n.User, n.UID, n.GID, n.Home),
		}.Normalized(), nil
	default:
		return Spec{}, fmt.Errorf("baseimage: unsupported base_image preset %q (supported: %s)", preset, RunnerBaseImageUbuntu2404)
	}
}

// Ubuntu2404ProvisionScript returns the root provisioning script for an Ubuntu
// 24.04 (Noble) runner base image matching GitHub's ubuntu-24.04 layout:
//   - amd64: /etc/apt/sources.list.d/ubuntu.sources with URIs: mirror+file:/etc/apt/apt-mirrors.txt
//     and /etc/apt/apt-mirrors.txt listing Ubuntu's archive/security mirrors.
//   - arm64: /etc/apt/sources.list.d/ubuntu.sources with URIs: http://ports.ubuntu.com/ubuntu-ports/
//   - udev installed (/etc/udev/rules.d + udevadm; hotbed-guestd starts systemd-udevd at boot).
//   - Baseline build/CI tools (git, gh, node, npm, clang, build-essential, sudo,
//     docker.io, patched fusermount3, sccache, rustup/cargo).
func Ubuntu2404ProvisionScript(user string, uid, gid int, home string) string {
	sudoers := fmt.Sprintf(`
# Grant the build user passwordless sudo to root inside the VM.
printf '#%%d ALL=(ALL:ALL) NOPASSWD: ALL\n' %[1]d > %[2]s
chmod 0440 %[2]s
visudo -cq
`, uid, SudoersFile)
	return fmt.Sprintf(`set -euo pipefail
export DEBIAN_FRONTEND=noninteractive

# Configure GitHub Actions-compatible Ubuntu 24.04 (noble) apt sources before
# installing packages so apt exercises the same mirror layout workflows expect.
rm -f /etc/apt/sources.list
mkdir -p /etc/apt/sources.list.d
case "$(uname -m)" in
  x86_64)
    cat > /etc/apt/apt-mirrors.txt <<'APT_MIRRORS_EOF'
http://archive.ubuntu.com/ubuntu/	priority:1
http://security.ubuntu.com/ubuntu/	priority:2
APT_MIRRORS_EOF
    chmod 0644 /etc/apt/apt-mirrors.txt
    cat > /etc/apt/sources.list.d/ubuntu.sources <<'APT_SOURCES_EOF'
Types: deb
URIs: mirror+file:/etc/apt/apt-mirrors.txt
Suites: noble noble-updates noble-backports noble-security
Components: main universe restricted multiverse
Signed-By: /usr/share/keyrings/ubuntu-archive-keyring.gpg
APT_SOURCES_EOF
    ;;
  aarch64)
    cat > /etc/apt/sources.list.d/ubuntu.sources <<'APT_SOURCES_EOF'
Types: deb
URIs: http://ports.ubuntu.com/ubuntu-ports/
Suites: noble noble-updates noble-backports noble-security
Components: main universe restricted multiverse
Signed-By: /usr/share/keyrings/ubuntu-archive-keyring.gpg
APT_SOURCES_EOF
    ;;
  *)
    echo "unsupported arch for ubuntu-24.04 base image: $(uname -m)" >&2
    exit 1
    ;;
esac
chmod 0644 /etc/apt/sources.list.d/ubuntu.sources

# Clean CI jobs bypass project setup steps. Keep lld for Bazel exec links
# and elfutils for ELF inspection here so jobs need no apt index refresh.
apt-get update -qq
apt-get install -y -qq --no-install-recommends \
  bash ca-certificates coreutils findutils curl git gh openssh-client \
  build-essential autoconf automake libtool clang lld elfutils ccache cmake ninja-build pkg-config \
  python3 python-is-python3 python3-pip python3-venv python3-dev \
  gzip tar xz-utils zstd zip unzip bzip2 lz4 brotli pigz p7zip-full zsync \
  jq procps psmisc iproute2 iputils-ping dnsutils net-tools netcat-openbsd socat lsof passwd \
  acl attr rsync patch file lsb-release gnupg software-properties-common wget aria2 \
  less nano vim-tiny time parallel bc flex bison cpio fakeroot patchelf shellcheck \
  dbus locales tzdata tree texinfo swig rpm sshpass strace e2fsprogs xfsprogs kmod \
  libseccomp-dev libssl-dev libelf-dev libicu-dev libsqlite3-dev libyaml-dev \
  libcurl4-openssl-dev zlib1g-dev libzstd-dev libffi-dev libbz2-dev liblzma-dev \
  libnss3-tools musl-tools sqlite3 fuse3 sudo udev \
  docker.io iptables uidmap
rm -rf /var/lib/apt/lists/*

mkdir -p /etc/udev/rules.d

# Install pinned Node.js 20 LTS (SHA-256 verified) into /usr/local to match
# GitHub's ubuntu-24.04 runner (Ubuntu 24.04's apt nodejs is v18.19.1, which
# lacks import.meta.dirname required by node20 actions such as pnpm/action-setup).
(
  set -euo pipefail
  node_ver=v20.20.2
  case "$(uname -m)" in
    x86_64)  arch=x64;   sha=df770b2a6f130ed8627c9782c988fda9669fa23898329a61a871e32f965e007d ;;
    aarch64) arch=arm64; sha=73093db209e4e9e09dd7d15a47aeaab1b74833830df03efa5f942a1122c5fa71 ;;
    *) echo "unsupported arch for node: $(uname -m)" >&2; exit 1 ;;
  esac
  tmp="$(mktemp -d /tmp/node-install.XXXXXX)"
  trap 'rm -rf "$tmp"' EXIT
  tarball="node-${node_ver}-linux-${arch}.tar.xz"
  curl --proto "=https" --tlsv1.2 -fsSL \
    "https://nodejs.org/dist/${node_ver}/${tarball}" \
    -o "$tmp/${tarball}"
  printf "%%s  %%s\n" "$sha" "$tmp/${tarball}" | sha256sum -c -
  tar -xJf "$tmp/${tarball}" -C /usr/local --strip-components=1 --no-same-owner \
    "node-${node_ver}-linux-${arch}/bin" \
    "node-${node_ver}-linux-${arch}/include" \
    "node-${node_ver}-linux-${arch}/lib" \
    "node-${node_ver}-linux-${arch}/share"
  node --version | grep -q '^v20\.'
  npm --version
)

if [ -x /usr/sbin/iptables-legacy ]; then
  update-alternatives --set iptables /usr/sbin/iptables-legacy
fi
if [ -x /usr/sbin/ip6tables-legacy ]; then
  update-alternatives --set ip6tables /usr/sbin/ip6tables-legacy
fi
mkdir -p /etc/docker /var/lib/docker
if [ ! -f /etc/docker/daemon.json ]; then
  cat > /etc/docker/daemon.json <<'DOCKER_CFG_EOF'
{
  "storage-driver": "overlay2",
  "features": {
    "buildkit": true
  }
}
DOCKER_CFG_EOF
  chmod 0644 /etc/docker/daemon.json
fi
if command -v update-ccache-symlinks >/dev/null 2>&1; then
  update-ccache-symlinks
fi
cat > /etc/ccache.conf <<'CCACHE_CFG_EOF'
disable = true
CCACHE_CFG_EOF

# Install pinned sccache binary (SHA-256 verified) into /usr/local/bin.
(
  set -euo pipefail
  sccache_ver=v0.20.1
  case "$(uname -m)" in
    x86_64)  triple=x86_64-unknown-linux-musl;  sha=c9f6c5a3ae84d9da0956b28c357a365827bda33f3383647fc0b67484c74a5ea9 ;;
    aarch64) triple=aarch64-unknown-linux-musl; sha=505324daad5fcbb1a3cab5d57d26ef42baf4d10b236df7de93a008196f1f2230 ;;
    *) echo "unsupported arch for sccache: $(uname -m)" >&2; exit 1 ;;
  esac
  tmp="$(mktemp -d /tmp/sccache-install.XXXXXX)"
  trap 'rm -rf "$tmp"' EXIT
  curl --proto "=https" --tlsv1.2 -fsSL \
    "https://github.com/mozilla/sccache/releases/download/${sccache_ver}/sccache-${sccache_ver}-${triple}.tar.gz" \
    -o "$tmp/sccache.tar.gz"
  printf "%%s  %%s\n" "$sha" "$tmp/sccache.tar.gz" | sha256sum -c -
  tar -xzf "$tmp/sccache.tar.gz" -C "$tmp"
  install -o root -g root -m 0755 "$tmp/sccache-${sccache_ver}-${triple}/sccache" /usr/local/bin/sccache
)

# Install a tiny compiled rustc-wrapper that delegates to sccache for the
# workspace user but bypasses sccache under root/sudo or cross-UID invocations,
# avoiding EACCES when root builds talk to a non-root sccache daemon (#16117).
` + hotbedRustcWrapperProvision + `

# Patch fusermount3 to allow unprivileged FUSE mounts over cladefs/Fxfs.
(
  set -euo pipefail
  tmp="$(mktemp -d /tmp/libfuse-build.XXXXXX)"
  trap 'rm -rf "$tmp"' EXIT
  curl --proto "=https" --tlsv1.2 -fsSL \
    "https://github.com/libfuse/libfuse/releases/download/fuse-3.17.2/fuse-3.17.2.tar.gz" \
    -o "$tmp/fuse.tar.gz"
  printf "3d932431ad94e86179e5265cddde1d67aa3bb2fb09a5bd35c641f86f2b5ed06f  %%s\n" "$tmp/fuse.tar.gz" | sha256sum -c -
  tar -xzf "$tmp/fuse.tar.gz" -C "$tmp"
  src="$tmp/fuse-3.17.2"
  cat > "$src/fuse_config.h" <<'FUSE_CFG_EOF'
#define PACKAGE_VERSION "3.17.2"
#define HAVE_LINUX_CLOSE_RANGE_H 1
FUSE_CFG_EOF
  python3 - "$src/util/fusermount.c" <<'PY_EOF'
import sys
p = sys.argv[1]
s = open(p).read()
needle = "0x2FC12FC1 /* ZFS_SUPER_MAGIC */,"
if needle not in s:
    raise SystemExit("fusermount.c whitelist anchor not found")
s = s.replace(needle, needle + "\n\t\t0x46784673 /* FXFS_SUPER_MAGIC */,", 1)
open(p, "w").write(s)
PY_EOF
  grep -q '0x46784673' "$src/util/fusermount.c"
  gcc -O2 -DFUSE_CONF='"/etc/fuse.conf"' -I"$src" -I"$src/include" -I"$src/lib" \
    "$src/util/fusermount.c" "$src/lib/mount_util.c" "$src/lib/util.c" \
    -o "$tmp/fusermount3"
  dpkg-divert --local --rename --add /usr/bin/fusermount3
  install -o root -g root -m 4755 "$tmp/fusermount3" /usr/bin/fusermount3
  /usr/bin/fusermount3 -V
  test -u /usr/bin/fusermount3
)

mkdir -p /etc/containers/containers.conf.d
cat > /etc/containers/containers.conf.d/50-hotbed.conf <<'CONTAINERS_EOF'
# Managed by hotbed. Workspaces run without a systemd user session, so default
# rootless podman/buildah to cgroupfs and file event logs.
[engine]
cgroup_manager = "cgroupfs"
events_logger = "file"
CONTAINERS_EOF
chmod 0644 /etc/containers/containers.conf.d/50-hotbed.conf

# Ubuntu 24.04 ships a default "ubuntu" account at UID/GID 1000. Reclaim that
# UID/GID when creating our non-root workspace user so ownership matches.
if getent passwd %[2]d >/dev/null 2>&1; then
  existing_user="$(getent passwd %[2]d | cut -d: -f1)"
  if [ "$existing_user" != %[1]s ]; then
    userdel -r "$existing_user" 2>/dev/null || userdel "$existing_user" || true
  fi
fi
if getent group %[3]d >/dev/null 2>&1; then
  existing_grp="$(getent group %[3]d | cut -d: -f1)"
  if [ "$existing_grp" != %[1]s ]; then
    groupdel "$existing_grp" 2>/dev/null || true
  fi
fi
if ! getent group %[3]d >/dev/null 2>&1; then
  groupadd -g %[3]d %[1]s
fi
grp="$(getent group %[3]d | cut -d: -f1)"
if ! getent passwd %[2]d >/dev/null 2>&1; then
  useradd -M -u %[2]d -g "$grp" -d %[4]s -s /bin/bash %[1]s
fi
if getent group docker >/dev/null 2>&1; then
  usermod -aG docker %[1]s
fi

mkdir -p /proc /sys /dev /run /tmp /var/tmp /etc \
  /work/.hotbed/bin /work/.hotbed/cargo /work/.hotbed/rustup \
  /work/.hotbed/go /work/.hotbed/cache /work/.hotbed/ccache /work/.hotbed/sccache %[4]s
chmod 1777 /tmp /var/tmp
ln -snf /proc/self/mounts /etc/mtab
chown -R %[2]d:%[3]d /work

# Install rustup + latest stable Rust into /work/.hotbed.
su -s /bin/bash %[1]s -c '
  set -euo pipefail
  export HOME=%[4]s
  export RUSTUP_HOME=/work/.hotbed/rustup
  export CARGO_HOME=/work/.hotbed/cargo
  case "$(uname -m)" in
    x86_64)  triple=x86_64-unknown-linux-gnu;  sha=b1c8cb14e30889e7e2999e6b69e62d9e9b9ffc0f4df8180564d306d9680e6c55 ;;
    aarch64) triple=aarch64-unknown-linux-gnu; sha=9f608c142e0e38a78957d0661ba1dfaf0b6fb37184cfaa4b9a0aa57af6184282 ;;
    *) echo "unsupported arch for rustup-init: $(uname -m)" >&2; exit 1 ;;
  esac
  tmp="$(mktemp /tmp/rustup-init.XXXXXX)"
  curl --proto "=https" --tlsv1.2 -fsSL "https://static.rust-lang.org/rustup/archive/1.29.3/${triple}/rustup-init" -o "$tmp"
  printf "%%s  %%s\n" "$sha" "$tmp" | sha256sum -c -
  chmod 0755 "$tmp"
  "$tmp" -y --no-modify-path --profile minimal --default-toolchain stable --component clippy,rustfmt
  rm -f "$tmp"
  if [ ! -f /work/.hotbed/cargo/config.toml ]; then
    cat > /work/.hotbed/cargo/config.toml <<'CARGO_CFG_EOF'
[build]
rustc-wrapper = "hotbed-rustc-wrapper"
CARGO_CFG_EOF
  fi
'

# Fail hard if any required runner file or baseline binary is missing.
test -f /etc/apt/sources.list.d/ubuntu.sources
test -d /etc/udev/rules.d
export PATH="/work/.hotbed/cargo/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
for bin in git gh curl wget rsync patch file bzip2 lz4 pigz 7z bc flex bison cpio setfacl getfacl setfattr gcc clang ld.lld eu-readelf cmake ninja autoconf automake autoreconf patchelf shellcheck pkg-config python python3 socat fuser strace ccache sccache hotbed-rustc-wrapper fusermount3 sudo udevadm node npm docker dockerd rustup cargo rustc; do
  command -v "$bin" >/dev/null 2>&1 || { echo "missing required tool in ubuntu-24.04 base image: $bin" >&2; exit 1; }
done
node --version | grep -q '^v20\.'
cargo --version && rustc --version && node --version && rsync --version | head -n 1
%[5]s`, shellQuote(user), uid, gid, shellQuote(home), sudoers)
}
