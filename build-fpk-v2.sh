#!/bin/sh
set -eu

root=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)
app="$root/dualcast-audio"
bridge="${BRIDGE_SRC:-$root/dualcast-miplay}"
out="$app/app/docker/bin"
mkdir -p "$out"
export GOOS=linux
version=${VERSION:-0.2.1}
for GOARCH in amd64 arm64; do
    export GOARCH
    case "$GOARCH" in amd64) machine=x86_64 ;; arm64) machine=aarch64 ;; esac
    (
        cd "$bridge"
        CGO_ENABLED=0 go build -trimpath -ldflags '-s -w' -o "$out/air-$GOARCH" ./cmd/dualcast-air
        CGO_ENABLED=1 CC="zig cc -target $machine-linux-musl -dynamic" \
            CGO_LDFLAGS="-Wl,--dynamic-linker=/lib/ld-musl-$machine.so.1" \
            go build -trimpath -ldflags "-linkmode=external -s -w -X github.com/miplay-bridge/miplay-bridge/internal/api.Version=$version" \
            -o "$out/miplay-$GOARCH" ./cmd/miplay-bridge
    )
done
chmod 755 "$out"/* "$app"/cmd/* "$app"/app/ui/index.cgi "$app"/app/docker/receiver-start
cd "$root"
fnpack build -d "$app" "$@"
