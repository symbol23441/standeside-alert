#!/bin/sh
# Build the release: the single alert program (cmd/alert-dispatch, published
# under the program name alert) for macOS and Linux, amd64 and arm64, plus the
# release packages. Run on the dev machine: sh build.sh
#
# Output in dist/:
#   alert-{darwin,linux}-{amd64,arm64}   static binaries, no libc, no cgo
#   standeside-alert-<version>-{darwin,linux}-{amd64,arm64}.tar.gz
#                                        unpack to standeside-alert/ with bin/alert,
#                                        deploy/ and the trigger/ writers
#   SHA256SUMS                           checksums of everything above
#
# Needs Go 1.22+; no Docker. Invoked as alert-dispatch the binary keeps the
# pre-0.3.0 behaviour, but releases ship only the alert name: the old
# alert-dispatch binary, the systemd timer and the two-program flow are gone
# (the service is `alert install`; see deploy/setup.sh).
set -eu
ROOT=$(cd "$(dirname "$0")" && pwd)
cd "$ROOT"
VERSION=$(git describe --tags --always --dirty 2>/dev/null || echo dev)
rm -rf dist && mkdir dist

for plat in darwin/amd64 darwin/arm64 linux/amd64 linux/arm64; do
  os=${plat%/*}; arch=${plat#*/}
  CGO_ENABLED=0 GOOS=$os GOARCH=$arch go build -trimpath \
    -ldflags "-s -w -X main.version=$VERSION" \
    -o "dist/alert-$os-$arch" "./cmd/alert-dispatch"
done

# Package: what a server or a Mac needs to run, no source, no git.
FILES="deploy/install.sh deploy/setup.sh
trigger/alert.sh trigger/alert-emit
trigger/go trigger/java trigger/node trigger/python
trigger/systemd-exit-alert/exit-alert.sh trigger/systemd-exit-alert/exit-alert@.service"
for plat in darwin/amd64 darwin/arm64 linux/amd64 linux/arm64; do
  os=${plat%/*}; arch=${plat#*/}
  name=standeside-alert-$VERSION-$os-$arch
  stage=dist/stage-$os-$arch/standeside-alert
  mkdir -p "$stage/bin"
  install -m 0755 "dist/alert-$os-$arch" "$stage/bin/alert"
  for f in $FILES; do
    mkdir -p "$stage/$(dirname "$f")"
    if [ -d "$f" ]; then
      cp -pR "$f" "$stage/$f"
    else
      cp -p "$f" "$stage/$f"
    fi
  done
  echo "$VERSION" > "$stage/VERSION"
  # Keep macOS metadata and extended attributes out: GNU tar would warn about
  # each. bsdtar (macOS) and GNU tar take different flags for that, so the
  # two tar lines below are spelled out rather than built from a variable.
  if COPYFILE_DISABLE=1 tar --no-mac-metadata -C "$ROOT" -cf /dev/null go.mod 2>/dev/null; then
    COPYFILE_DISABLE=1 tar --no-xattrs --no-mac-metadata --no-acls --uid 0 --gid 0 --uname "" --gname "" \
      -C "dist/stage-$os-$arch" -czf "dist/$name.tar.gz" standeside-alert
  else
    COPYFILE_DISABLE=1 tar --numeric-owner --owner=0 --group=0 --no-xattrs --no-acls \
      -C "dist/stage-$os-$arch" -czf "dist/$name.tar.gz" standeside-alert
  fi
  rm -rf "dist/stage-$os-$arch"
done

cd dist
# The eight artifacts: four binaries and four packages. SHA256SUMS itself is
# not listed (the redirect would create it before the checksums run).
if command -v sha256sum >/dev/null; then
  sha256sum ./alert-darwin-amd64 ./alert-darwin-arm64 ./alert-linux-amd64 ./alert-linux-arm64 ./*.tar.gz
else
  shasum -a 256 ./alert-darwin-amd64 ./alert-darwin-arm64 ./alert-linux-amd64 ./alert-linux-arm64 ./*.tar.gz
fi | sed 's| \./| |' > SHA256SUMS
echo "built $VERSION:"
cat SHA256SUMS
