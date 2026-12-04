#!/usr/bin/env bash
# Installs the pinned toolchain of tools/versions.env into PREFIX (default: <repo>/.tools), checking every download
# against its publisher's SHA-256 (plan P1.0 T17). The dev container runs this with PREFIX=/opt/arena-tools, so the
# container and a bare Linux machine get the same binaries. Usage: tools/bootstrap.sh [PREFIX]
set -euo pipefail

here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
# shellcheck source=versions.env
. "$here/versions.env"
prefix=${1:-$(cd "$here/.." && pwd)/.tools}

case "$(uname -s)-$(uname -m)" in
  Linux-x86_64) arch=AMD64 go_arch=amd64 node_arch=x64 buf_arch=x86_64 tw_arch=x64 ;;
  Linux-aarch64 | Linux-arm64) arch=ARM64 go_arch=arm64 node_arch=arm64 buf_arch=aarch64 tw_arch=arm64 ;;
  *) echo "bootstrap: no pinned binaries for $(uname -sm); use the dev container (.devcontainer/)" >&2; exit 1 ;;
esac

sha() { local v="${1}_SHA256_${arch}"; printf '%s' "${!v}"; }

mkdir -p "$prefix/bin"
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

# fetch URL SHA256 FILE: download URL to FILE and fail unless its SHA-256 matches.
fetch() {
  curl -fsSL --retry 3 -o "$3" "$1"
  echo "$2  $3" | sha256sum -c --quiet - || { echo "bootstrap: checksum mismatch for $1" >&2; exit 1; }
}

# installed NAME VERSION: true when this exact version is already in place.
installed() { [[ -f "$prefix/.installed-$1-$2" ]]; }
mark() { rm -f "$prefix/.installed-$1-"*; touch "$prefix/.installed-$1-$2"; echo "bootstrap: $1 $2"; }

if ! installed go "$GO_VERSION"; then
  fetch "https://go.dev/dl/go${GO_VERSION}.linux-${go_arch}.tar.gz" "$(sha GO)" "$tmp/go.tgz"
  rm -rf "$prefix/go" && tar -C "$prefix" -xzf "$tmp/go.tgz"
  mark go "$GO_VERSION"
fi

if ! installed node "$NODE_VERSION"; then
  fetch "https://nodejs.org/dist/v${NODE_VERSION}/node-v${NODE_VERSION}-linux-${node_arch}.tar.xz" "$(sha NODE)" "$tmp/node.txz"
  rm -rf "$prefix/node" && mkdir -p "$prefix/node" && tar -C "$prefix/node" --strip-components=1 -xJf "$tmp/node.txz"
  mark node "$NODE_VERSION"
fi

if ! installed golangci-lint "$GOLANGCI_LINT_VERSION"; then
  name="golangci-lint-${GOLANGCI_LINT_VERSION}-linux-${go_arch}"
  fetch "https://github.com/golangci/golangci-lint/releases/download/v${GOLANGCI_LINT_VERSION}/${name}.tar.gz" \
    "$(sha GOLANGCI_LINT)" "$tmp/gcl.tgz"
  tar -C "$tmp" -xzf "$tmp/gcl.tgz" && install -m 0755 "$tmp/$name/golangci-lint" "$prefix/bin/golangci-lint"
  mark golangci-lint "$GOLANGCI_LINT_VERSION"
fi

if ! installed buf "$BUF_VERSION"; then
  fetch "https://github.com/bufbuild/buf/releases/download/v${BUF_VERSION}/buf-Linux-${buf_arch}" "$(sha BUF)" "$tmp/buf"
  install -m 0755 "$tmp/buf" "$prefix/bin/buf"
  mark buf "$BUF_VERSION"
fi

if ! installed tailwindcss "$TAILWIND_VERSION"; then
  fetch "https://github.com/tailwindlabs/tailwindcss/releases/download/v${TAILWIND_VERSION}/tailwindcss-linux-${tw_arch}" \
    "$(sha TAILWIND)" "$tmp/tailwindcss"
  install -m 0755 "$tmp/tailwindcss" "$prefix/bin/tailwindcss"
  mark tailwindcss "$TAILWIND_VERSION"
fi

echo "bootstrap: toolchain ready in $prefix (put $prefix/bin, $prefix/go/bin and $prefix/node/bin first on PATH; make does)"
