# Invoked by hotbed-guestd in a private mount namespace inside an amd64 VM.
# Keep the command in guestd's cgroup (including its children). Docker only
# supplies the pinned filesystem, never a detached daemon-owned test process.
set -euo pipefail
export PATH=/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin DEBIAN_FRONTEND=noninteractive
launcher=$1
envfile=$2
workdir=$4
shift
cleanup() {
    rm -f "$envfile"
    if [[ -n ${archive:-} ]]; then rm -f "$archive"; fi
    if [[ -n ${container:-} ]]; then docker rm "$container" >/dev/null; fi
}
trap cleanup EXIT
root=/var/lib/hotbed-arm64-v1
image=buildpack-deps:trixie@sha256:9ee2912b56201d736f585ef31f2ded84cd003b072c500d771d754d02c7f66dcc

# Registration is kernel state, so repeat this check after each VM boot.
d=/proc/sys/fs/binfmt_misc
mountpoint -q "$d" || mount -t binfmt_misc binfmt_misc "$d"
if [[ ! -e $d/qemu-aarch64 ]]; then
    if [[ ! -f /usr/lib/binfmt.d/qemu-aarch64.conf ]]; then
        echo 'hotbed: installing QEMU for ARM64' >&2
        apt-get update -qq
        apt-get install -y -qq --no-install-recommends qemu-user qemu-user-binfmt
    fi
    # F keeps the interpreter open across chroot. C lets the guest's own
    # setuid sudo work for repository steps, just as in a native workspace.
    if [[ ! -e $d/qemu-aarch64 ]]; then
        sed 's/:OPF$/:OCPF/' /usr/lib/binfmt.d/qemu-aarch64.conf > "$d/register"
    fi
fi
if ! grep -qx enabled "$d/qemu-aarch64" || ! grep -q '^flags: .*C' "$d/qemu-aarch64" ||
    ! grep -q '^flags: .*F' "$d/qemu-aarch64"; then
    echo 'hotbed: ARM64 requires enabled QEMU binfmt with the C and F flags. Retry in a fresh workspace.' >&2
    exit 1
fi

if [[ ! -f $root/.ready ]]; then
    echo 'hotbed: preparing isolated Debian ARM64 userspace' >&2
    rm -rf "$root"
    mkdir -p "$root"
    container=$(docker create --platform linux/arm64 "$image" /bin/true)
    docker export "$container" | tar -C "$root" -xpf -
    docker rm "$container" >/dev/null
    unset container
fi
for dir in /dev /proc /sys /run; do
    mount --rbind "$dir" "$root$dir"
done
for file in /etc/hosts /etc/resolv.conf; do
    mount --bind "$file" "$root$file"
done
touch "$root/launcher"
mount --bind "$launcher" "$root/launcher"
if [[ $(chroot "$root" /usr/bin/uname -m) != aarch64 ]]; then
    echo 'hotbed: QEMU could not execute ARM64 binaries. Retry in a fresh workspace.' >&2
    exit 1
fi

if [[ ! -f $root/.ready ]]; then
    echo 'hotbed: installing ARM64 build tools' >&2
    chroot "$root" apt-get update -qq
    chroot "$root" apt-get install -y -qq --no-install-recommends sudo rustup jq
    chroot "$root" groupadd -g "$SUDO_GID" hotbed
    chroot "$root" useradd -M -u "$SUDO_UID" -g "$SUDO_GID" -d /work/.hotbed/home -s /bin/bash hotbed
    echo 'hotbed ALL=(ALL:ALL) NOPASSWD: ALL' > "$root/etc/sudoers.d/hotbed"
    chmod 0440 "$root/etc/sudoers.d/hotbed"
    mkdir -p "$root"/work/.hotbed/{bin,home,cargo,rustup,go,cache,env.d,data}
    chown -R "$SUDO_UID:$SUDO_GID" "$root/work"

    # Download and unpack with native tools. Pin both ARM64 archives just
    # like the image so a different build cannot enter a warm workspace.
    archive=$(mktemp)
    curl -fsSL --retry 3 https://go.dev/dl/go1.27.4.linux-arm64.tar.gz -o "$archive"
    echo "3392582988a273a87ab5043ee1b2c9c17a2c3c00580bf9326c47a2e0aaaeac92  $archive" | sha256sum -c -
    tar -C "$root/usr/local" -xzf "$archive"
    curl -fsSL --retry 3 https://nodejs.org/dist/v24.22.3/node-v24.22.3-linux-arm64.tar.xz -o "$archive"
    echo "6e51a2ada00f0011cc266f65d98922b403d7ad88f809ca2aa615a5fe1ce6e86c  $archive" | sha256sum -c -
    tar -C "$root/usr/local" --strip-components=1 -xJf "$archive"
    rm -f "$archive"
    unset archive
    ln -s /usr/local/go/bin/{go,gofmt} "$root/usr/local/bin/"
    chroot "$root" /usr/local/bin/node /usr/local/bin/corepack enable --install-directory /usr/local/bin pnpm
    # Use the VM's native rustup to unpack the compiler, then check it
    # with the ARM rustup and loader that will actually run the build.
    rustup=(setpriv --reuid="$SUDO_UID" --regid="$SUDO_GID" --clear-groups
        env HOME="$root/work/.hotbed/home" RUSTUP_HOME="$root/work/.hotbed/rustup"
        CARGO_HOME="$root/work/.hotbed/cargo" /work/.hotbed/cargo/bin/rustup)
    "${rustup[@]}" set default-host aarch64-unknown-linux-gnu
    "${rustup[@]}" set profile minimal
    "${rustup[@]}" toolchain install stable-aarch64-unknown-linux-gnu --force-non-host --no-self-update
    chroot --userspec="$SUDO_UID:$SUDO_GID" "$root" env HOME=/work/.hotbed/home \
        RUSTUP_HOME=/work/.hotbed/rustup CARGO_HOME=/work/.hotbed/cargo rustc -vV
    touch "$root/.ready"
fi
if [[ $workdir != /work ]]; then
    mkdir -p "$root$workdir"
    mount --bind "/work/.hotbed/arm64/${workdir#/work/}" "$root$workdir"
fi
exec chroot --userspec="$SUDO_UID:$SUDO_GID" "$root" /launcher --inside-arm64 "$@"
