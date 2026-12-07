#!/usr/bin/env bash
# Checks that every tool on PATH runs at the version pinned in tools/versions.env, and that Docker (for testcontainers)
# and Playwright's Chromium (for the UI checks) work (plan P1.0 T17). Exits non-zero on any mismatch.
set -uo pipefail

here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
root=$(cd "$here/.." && pwd)
# shellcheck source=versions.env
. "$here/versions.env"

fail=0
row() { printf '%-15s %-10s %-10s %s\n' "$1" "$2" "$3" "$4"; }
# check NAME WANT GOT
check() {
  if [[ "$3" == "$2" ]]; then row "$1" "$2" "$3" ok; else row "$1" "$2" "${3:-missing}" FAIL; fail=1; fi
}
first() { grep -Eo "$1" | head -1; }

row tool want got result
check go "$GO_VERSION" "$(go version 2>/dev/null | first 'go[0-9.]+' | sed 's/^go//')"
check node "$NODE_VERSION" "$(node --version 2>/dev/null | sed 's/^v//')"
check golangci-lint "$GOLANGCI_LINT_VERSION" "$(golangci-lint version 2>/dev/null | first '[0-9]+\.[0-9]+\.[0-9]+')"
check buf "$BUF_VERSION" "$(buf --version 2>/dev/null)"
check tailwindcss "$TAILWIND_VERSION" "$(tailwindcss --help 2>/dev/null | first 'v[0-9.]+' | sed 's/^v//')"
check vacuum "$VACUUM_VERSION" "$(vacuum version 2>/dev/null | first '[0-9]+\.[0-9]+\.[0-9]+')"
check kiota "$KIOTA_VERSION" "$(kiota --version 2>/dev/null | first '^[0-9]+\.[0-9]+\.[0-9]+')"
check dotnet "$DOTNET_SDK_VERSION" "$(dotnet --version 2>/dev/null)"
if grep -q "oapi-codegen/v2/cmd/oapi-codegen" "$root/go.mod" 2>/dev/null; then
  got=$(cd "$root" && go list -m -f '{{.Version}}' github.com/oapi-codegen/oapi-codegen/v2 2>/dev/null)
  check oapi-codegen "v$(cd "$root" && go tool oapi-codegen -version 2>/dev/null | first '[0-9]+\.[0-9]+\.[0-9]+')" "$got"
fi
if grep -q "a-h/templ/cmd/templ" "$root/go.mod" 2>/dev/null; then
  check templ "$TEMPL_VERSION" "$(cd "$root" && go tool templ version 2>/dev/null | sed 's/^v//')"
fi

if command -v cc >/dev/null; then row cc - present ok; else row cc - missing "FAIL (the race detector needs a C compiler)"; fail=1; fi

if docker info >/dev/null 2>&1; then
  row docker - "$(docker version --format '{{.Server.Version}}' 2>/dev/null)" ok
else
  row docker - unreachable FAIL; fail=1
fi

pc="$root/tools/prototype-check"
if [[ ! -d "$pc" ]]; then
  :  # no prototype checks in this repository
elif [[ -d "$pc/node_modules/playwright-core" ]]; then
  got=$(node -p 'require(process.argv[1]+"/node_modules/playwright-core/package.json").version' "$pc")
  check playwright-core "$PLAYWRIGHT_CORE_VERSION" "$got"
  if (cd "$pc" && node -e 'require("playwright-core").chromium.launch().then(b => b.close())' >/dev/null 2>&1); then
    row chromium - launches ok
  else
    row chromium - "no launch" "FAIL (run: npx playwright-core install --with-deps chromium in $pc)"; fail=1
  fi
else
  row playwright-core "$PLAYWRIGHT_CORE_VERSION" "not installed" "FAIL (run: npm ci in $pc)"; fail=1
fi

# arena and arena-oss share one toolchain (plan P1.0 D8): their copies of these files must be identical.
other_root="$root/../arena-oss"
[[ "$(basename "$root")" == arena-oss ]] && other_root="$root/../arena"
if [[ -d "$other_root/tools" ]]; then
  for f in versions.env bootstrap.sh doctor.sh; do
    if cmp -s "$here/$f" "$other_root/tools/$f"; then row "$f" - "same as $(basename "$other_root")" ok
    else row "$f" - "differs from $(basename "$other_root")" FAIL; fail=1; fi
  done
fi

exit $fail
