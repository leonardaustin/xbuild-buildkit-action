#!/usr/bin/env bash
set -euo pipefail

out=${1:-bin}
mkdir -p -- "$out"
out=$(cd -- "$out" && pwd)
cd "$(dirname "$0")"

export GOTOOLCHAIN=go1.26.12 CGO_ENABLED=0 GOWORK=off GOFLAGS='' GOENV=off
export GOOS=linux GOAMD64=v1 GOARM64=v8.0
for arch in amd64 arm64; do
  GOARCH=$arch go build -trimpath -buildvcs=false -ldflags='-s -w' \
    -o "$out/s3cache-linux-$arch" ./cmd/s3cache
done

cd "$out"
sum=(sha256sum)
if ! command -v sha256sum >/dev/null; then sum=(shasum -a 256); fi
chmod 755 s3cache-linux-{amd64,arm64}
"${sum[@]}" s3cache-linux-{amd64,arm64} > SHA256SUMS
