# hotbed: every-pull
set -euo pipefail
# The cf-controller bundle that the CLI tests and dev-cockpit run in workerd
# (internal/cfbundle). Built here so a base holds one matching its commit,
# and so its dependencies are installed for rebuilding a changed checkout.
pnpm -C cf-controller install --frozen-lockfile
pnpm -C cf-controller run build
