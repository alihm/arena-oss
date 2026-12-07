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
  Linux-x86_64) arch=AMD64 go_arch=amd64 node_arch=x64 buf_arch=x86_64 tw_arch=x64 vac_arch=x86_64 ms_arch=x64 ;;
  Linux-aarch64 | Linux-arm64) arch=ARM64 go_arch=arm64 node_arch=arm64 buf_arch=aarch64 tw_arch=arm64 vac_arch=arm64 ms_arch=arm64 ;;
  *) echo "bootstrap: no pinned binaries for $(uname -sm); use the dev container (.devcontainer/)" >&2; exit 1 ;;
esac

sha() { local v="${1}_SHA${2:-256}_${arch}"; printf '%s' "${!v}"; }

mkdir -p "$prefix/bin"
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

# fetch URL HASH FILE [BITS]: download URL to FILE and fail unless its SHA-256 (or SHA-BITS) matches.
fetch() {
  curl -fsSL --retry 3 -o "$3" "$1"
  echo "$2  $3" | "sha${4:-256}sum" -c --quiet - || { echo "bootstrap: checksum mismatch for $1" >&2; exit 1; }
}

# unpack_zip ZIP DIR: the dev container has unzip, a bare Ubuntu usually has python3 instead.
unpack_zip() {
  if command -v unzip >/dev/null; then unzip -q -o "$1" -d "$2"; else python3 -m zipfile -e "$1" "$2"; fi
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

if ! installed vacuum "$VACUUM_VERSION"; then
  fetch "https://github.com/daveshanley/vacuum/releases/download/v${VACUUM_VERSION}/vacuum_${VACUUM_VERSION}_linux_${vac_arch}.tar.gz" \
    "$(sha VACUUM)" "$tmp/vacuum.tgz"
  mkdir -p "$tmp/vacuum" && tar -C "$tmp/vacuum" -xzf "$tmp/vacuum.tgz" && install -m 0755 "$tmp/vacuum/vacuum" "$prefix/bin/vacuum"
  mark vacuum "$VACUUM_VERSION"
fi

if ! installed kiota "$KIOTA_VERSION"; then
  fetch "https://github.com/microsoft/kiota/releases/download/v${KIOTA_VERSION}/linux-${ms_arch}.zip" "$(sha KIOTA)" "$tmp/kiota.zip"
  rm -rf "$prefix/kiota" && mkdir -p "$prefix/kiota" && unpack_zip "$tmp/kiota.zip" "$prefix/kiota"
  chmod 0755 "$prefix/kiota/kiota" && ln -sf ../kiota/kiota "$prefix/bin/kiota"
  mark kiota "$KIOTA_VERSION"
fi

if ! installed dotnet "$DOTNET_SDK_VERSION"; then
  fetch "https://builds.dotnet.microsoft.com/dotnet/Sdk/${DOTNET_SDK_VERSION}/dotnet-sdk-${DOTNET_SDK_VERSION}-linux-${ms_arch}.tar.gz" \
    "$(sha DOTNET_SDK 512)" "$tmp/dotnet.tgz" 512
  rm -rf "$prefix/dotnet" && mkdir -p "$prefix/dotnet" && tar -C "$prefix/dotnet" -xzf "$tmp/dotnet.tgz"
  ln -sf ../dotnet/dotnet "$prefix/bin/dotnet"
  mark dotnet "$DOTNET_SDK_VERSION"
fi

echo "bootstrap: toolchain ready in $prefix (put $prefix/bin, $prefix/go/bin and $prefix/node/bin first on PATH; make does)"
