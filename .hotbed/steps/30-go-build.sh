# hotbed: every-pull
set -euo pipefail
go version

# Populate the Go build cache for packages and tests. Linking disposable
# binaries and starting each test process made every pull expensive (#17971).
go list -deps -test -export ./... >/dev/null
