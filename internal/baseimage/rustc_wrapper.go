package baseimage

// hotbedRustcWrapperProvision compiles /usr/local/bin/hotbed-rustc-wrapper,
// a tiny C rustc-wrapper used in /work/.hotbed/cargo/config.toml instead of
// invoking sccache directly.
//
// Why: when a build runs under root/sudo (or another UID) inside a workspace
// whose sccache daemon belongs to the non-root workspace user, invoking sccache
// directly connects to the non-root daemon and fails with EACCES writing
// dep-info into root-owned target/ directories (board #16117), or conversely
// poisons /work/.hotbed/sccache with root-owned files. Bypassing sccache when
// euid == 0 or when SCCACHE_DIR / SCCACHE_SERVER_UDS belongs to another UID
// keeps non-root builds cached with zero shell-fork overhead while making
// sudo/root builds completely safe.
//
// NOTE: This string is interpolated into a fmt.Sprintf format string, so it
// must not contain unescaped percent signs.
const hotbedRustcWrapperProvision = `(
  set -euo pipefail
  tmp="$(mktemp -d /tmp/hotbed-rustc-wrapper.XXXXXX)"
  trap 'rm -rf "$tmp"' EXIT
  cat > "$tmp/wrapper.c" <<'WRAPPER_C_EOF'
#include <errno.h>
#include <stdlib.h>
#include <string.h>
#include <sys/stat.h>
#include <unistd.h>

int main(int argc, char **argv) {
    if (argc < 2) return 1;
    uid_t uid = geteuid();
    // Cargo probes rustc during repository setup. A version query has
    // no artifact to cache and must not wait on the cache server (#18079).
    int version = argc == 3 && (strcmp(argv[2], "-vV") == 0 ||
                               strcmp(argv[2], "-V") == 0 ||
                               strcmp(argv[2], "--version") == 0);
    if (uid == 0 || version) {
        execvp(argv[1], &argv[1]);
        return 127;
    }
    const char *dir = getenv("SCCACHE_DIR");
    if (dir && dir[0] && access(dir, W_OK | X_OK) != 0) {
        execvp(argv[1], &argv[1]);
        return 127;
    }
    const char *uds = getenv("SCCACHE_SERVER_UDS");
    if (uds && uds[0]) {
        struct stat st;
        if (stat(uds, &st) == 0) {
            if (st.st_uid != uid) {
                execvp(argv[1], &argv[1]);
                return 127;
            }
        } else if (errno == EACCES || errno == EPERM) {
            execvp(argv[1], &argv[1]);
            return 127;
        }
    }
    argv[0] = "/usr/local/bin/sccache";
    execv("/usr/local/bin/sccache", argv);
    execvp(argv[1], &argv[1]);
    return 127;
}
WRAPPER_C_EOF
  gcc -O2 -Wall -Werror "$tmp/wrapper.c" -o "$tmp/hotbed-rustc-wrapper"
  install -o root -g root -m 0755 "$tmp/hotbed-rustc-wrapper" /usr/local/bin/hotbed-rustc-wrapper
)`
