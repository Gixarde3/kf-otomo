#!/bin/sh
# Cross-compiles the otomo CLI into dist/ as single static binaries.
#
#   ./build.sh                 # version from `git describe`, or "dev"
#   VERSION=1.2.0 ./build.sh   # stamp an explicit version
#
# CGO is off, so every binary is static and needs nothing installed; -trimpath and
# -s -w keep local paths and debug tables out of it.
set -eu
cd "$(dirname "$0")"
version=${VERSION:-$(git describe --tags --always --dirty 2>/dev/null || echo dev)}
mkdir -p dist
for target in windows/amd64 linux/amd64 darwin/arm64; do
    os=${target%/*}
    arch=${target#*/}
    out="dist/otomo-$os-$arch"
    [ "$os" = windows ] && out="$out.exe"
    CGO_ENABLED=0 GOOS=$os GOARCH=$arch go build -trimpath \
        -ldflags "-s -w -X github.com/otomo-live/otomo/services/cli/internal/otomo.Version=$version" \
        -o "$out" .
    printf '%-32s %s bytes\n' "$out" "$(wc -c < "$out" | tr -d ' ')"
done
