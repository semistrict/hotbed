# hotbed: every-pull
set -euo pipefail

# buf.gen.yaml invokes the core package's plugin for both TypeScript outputs,
# and @hotbed/ui tests/typecheck share the same root pnpm workspace lockfile.
# The controller has its own lockfile, so its install does not provide these.
pnpm install --frozen-lockfile --filter @hotbed/core --filter @hotbed/ui --fail-if-no-match
packages/core/node_modules/.bin/protoc-gen-es --version

# Package discovery skips the tools pinned in go.mod. Warm their module and
# executable caches without regenerating files in the checkout.
go tool buf --version
go tool protoc-gen-go --version
go tool protoc-gen-connect-go --version
