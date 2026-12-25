package baseimage

// hotbedRustcWrapperProvision compiles /usr/local/bin/hotbed-rustc-wrapper,
// a tiny C rustc-wrapper used in /work/.hotbed/cargo/config.toml instead of
// invoking sccache directly.
//
// Why:
//   - When a build runs under root/sudo (or another UID) inside a workspace
//     whose sccache daemon belongs to the non-root workspace user, invoking
//     sccache directly connects to the non-root daemon and fails with EACCES
//     writing dep-info into root-owned target/ directories (board #16117), or
//     conversely poisons /work/.hotbed/sccache with root-owned files.
//   - Cargo version probes (-vV/-V/--version) have nothing to cache and must
//     not wait on the sccache server (board #18079).
//   - sccache caches rlib and staticlib crates, hashing only direct --extern
//     rlibs and direct -l static= libraries — never indirect rlibs resolved via
//     -L dependency=. Unlike rlibs, a staticlib bundles object code from
//     transitive dependencies, so changing only an indirect -sys crate's C
//     objects (leaving direct rlibs byte-identical) produces a stale staticlib
//     cache hit (board #19934). Bypassing sccache whenever any --crate-type
//     includes staticlib avoids stale archives while keeping rlib builds cached.
//
// NOTE: This string is interpolated into a fmt.Sprintf format string, so it
// must not contain unescaped percent signs.
const hotbedRustcWrapperProvision = `(
  set -euo pipefail
  tmp="$(mktemp -d /tmp/hotbed-rustc-wrapper.XXXXXX)"
  trap 'rm -rf "$tmp"' EXIT
  cat > "$tmp/wrapper.c" <<'WRAPPER_C_EOF'
#define _POSIX_C_SOURCE 200809L
#include <ctype.h>
#include <errno.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/stat.h>
#include <unistd.h>

static int has_staticlib_token(const char *s) {
    const char *p = s;
    for (;;) {
        const char *comma = strchr(p, ',');
        size_t len = comma ? (size_t)(comma - p) : strlen(p);
        if (len == 9 && memcmp(p, "staticlib", 9) == 0) {
            return 1;
        }
        if (!comma) {
            return 0;
        }
        p = comma + 1;
    }
}

static int inspect_arg(const char *arg, int *expect_crate_type, int *end_of_opts) {
    if (*expect_crate_type) {
        *expect_crate_type = 0;
        return has_staticlib_token(arg);
    }
    if (*end_of_opts) {
        return 0;
    }
    if (strcmp(arg, "--") == 0) {
        *end_of_opts = 1;
        return 0;
    }
    if (strcmp(arg, "--crate-type") == 0) {
        *expect_crate_type = 1;
        return 0;
    }
    if (strncmp(arg, "--crate-type=", 13) == 0) {
        return has_staticlib_token(arg + 13);
    }
    return 0;
}

// rustc expands @response files one trimmed non-empty line per argument and
// does not expand nested @files (rustc_driver_impl/src/args.rs).
// Returns 1 on staticlib hit, 0 if read without hit, -1 if path could not be opened.
static int inspect_response_file(const char *path, int *expect_crate_type, int *end_of_opts) {
    FILE *fp = fopen(path, "r");
    if (!fp) {
        return -1;
    }
    char *line = NULL;
    size_t cap = 0;
    ssize_t n;
    int hit = 0;
    while ((n = getline(&line, &cap, fp)) >= 0) {
        char *start = line;
        char *end = line + n;
        while (start < end && isspace((unsigned char)*start)) {
            start++;
        }
        while (end > start && isspace((unsigned char)end[-1])) {
            end--;
        }
        if (start == end) {
            continue;
        }
        *end = '\0';
        if (inspect_arg(start, expect_crate_type, end_of_opts)) {
            hit = 1;
            break;
        }
        if (*end_of_opts) {
            break;
        }
    }
    free(line);
    fclose(fp);
    return hit;
}

// sccache hashes direct --extern rlibs, not indirect rlibs resolved via
// -L dependency=, so a staticlib can hit a stale cache entry when only an
// indirect -sys crate's C objects changed (board #19934).
static int builds_staticlib(int argc, char **argv) {
    int expect_crate_type = 0;
    int end_of_opts = 0;
    for (int i = 2; i < argc; i++) {
        const char *arg = argv[i];
        if (!end_of_opts && arg[0] == '@' && arg[1] != '\0') {
            int res = inspect_response_file(arg + 1, &expect_crate_type, &end_of_opts);
            if (res == 1) {
                return 1;
            }
            if (res == 0) {
                if (end_of_opts) {
                    break;
                }
                continue;
            }
        }
        if (inspect_arg(arg, &expect_crate_type, &end_of_opts)) {
            return 1;
        }
        if (end_of_opts) {
            break;
        }
    }
    return 0;
}

int main(int argc, char **argv) {
    if (argc < 2) return 1;
    uid_t uid = geteuid();
    // Cargo probes rustc during repository setup. A version query has
    // no artifact to cache and must not wait on the cache server (#18079).
    int version = argc == 3 && (strcmp(argv[2], "-vV") == 0 ||
                               strcmp(argv[2], "-V") == 0 ||
                               strcmp(argv[2], "--version") == 0);
    if (uid == 0 || version || builds_staticlib(argc, argv)) {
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
