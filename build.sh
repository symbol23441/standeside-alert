#!/bin/sh
# Cross-compile alert-dispatch for Linux. Run on the dev machine: sh build.sh
# Output: dist/alert-dispatch-linux-{amd64,arm64} (static, no libc needed) and dist/SHA256SUMS.
# Needs Go 1.22+; no Docker, no cgo.
set -eu
ROOT=$(cd "$(dirname "$0")" && pwd)
cd "$ROOT"
VERSION=$(git describe --tags --always --dirty 2>/dev/null || echo dev)
rm -rf dist && mkdir dist
for arch in amd64 arm64; do
  CGO_ENABLED=0 GOOS=linux GOARCH=$arch go build -trimpath \
    -ldflags "-s -w -X main.version=$VERSION" \
    -o "dist/alert-dispatch-linux-$arch" ./cmd/alert-dispatch
done
cd dist
if command -v sha256sum >/dev/null; then sha256sum alert-dispatch-linux-*; else shasum -a 256 alert-dispatch-linux-*; fi > SHA256SUMS
echo "built $VERSION:"
cat SHA256SUMS
