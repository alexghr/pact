#!/usr/bin/env bash
set -euo pipefail

usage() {
  printf 'Usage: %s [--version VERSION] [--output PATH]\n' "$0" >&2
}

version=""
output="pact"

while [[ $# -gt 0 ]]; do
  case "$1" in
    --version)
      if [[ $# -lt 2 || -z "$2" ]]; then
        usage
        exit 2
      fi
      version="$2"
      shift 2
      ;;
    --output)
      if [[ $# -lt 2 || -z "$2" ]]; then
        usage
        exit 2
      fi
      output="$2"
      shift 2
      ;;
    -h|--help)
      usage
      exit 0
      ;;
    *)
      printf 'Unknown argument: %s\n' "$1" >&2
      usage
      exit 2
      ;;
  esac
done

if [[ "$output" != /* ]]; then
  output="$PWD/$output"
fi

repo_root="$(git rev-parse --show-toplevel)"
cd "$repo_root"

if [[ -z "$version" ]]; then
  version="$(git rev-parse --abbrev-ref HEAD)-$(git rev-parse --short HEAD)"
fi

if [[ "$version" == *[[:space:]]* ]]; then
  printf 'Version must not contain whitespace: %q\n' "$version" >&2
  exit 2
fi

mkdir -p "$(dirname "$output")"

# Rebuild the static Linux container helpers embedded into the host binary.
rm -rf internal/images/context/agent/bin
mkdir -p internal/images/context/agent/bin
for arch in amd64 arm64; do
  CGO_ENABLED=0 GOOS=linux GOARCH="$arch" go build -trimpath \
    -o "internal/images/context/agent/bin/pact-git-client-linux-$arch" ./cmd/git-client
  CGO_ENABLED=0 GOOS=linux GOARCH="$arch" go build -trimpath \
    -o "internal/images/context/agent/bin/pact-agent-linux-$arch" ./cmd/pact-agent
done

host_os="$(go env GOOS)"
version_ldflag="-X=github.com/alexghr/pact/internal/version.Version=$version"

case "$host_os" in
  linux)
    cc="${CC:-gcc}"
    if ! command -v "$cc" >/dev/null 2>&1; then
      printf 'Missing C compiler %q\n' "$cc" >&2
      exit 1
    fi
    CGO_ENABLED=1 CC="$cc" go build -trimpath \
      -tags "sqlite_omit_load_extension" \
      -ldflags "-s -w $version_ldflag" \
      -o "$output" ./cmd/pact
    ;;
  darwin)
    cc="${CC:-clang}"
    if ! command -v "$cc" >/dev/null 2>&1; then
      printf 'Missing C compiler %q\n' "$cc" >&2
      exit 1
    fi
    # Match Go 1.27's minimum supported macOS version so binaries built on
    # newer runners remain runnable on macOS 13+.
    export MACOSX_DEPLOYMENT_TARGET="${MACOSX_DEPLOYMENT_TARGET:-13.0}"
    CGO_ENABLED=1 CC="$cc" go build -trimpath \
      -tags "sqlite_omit_load_extension" \
      -ldflags "-s -w $version_ldflag" \
      -o "$output" ./cmd/pact
    ;;
  *)
    printf 'Unsupported host OS for portable build: %s\n' "$host_os" >&2
    exit 1
    ;;
esac
