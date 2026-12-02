#!/bin/sh
# Build the release packages. Run on the dev machine: sh deploy/package.sh
#
# Output in dist/:
#   standeside-alert-<version>-linux-{amd64,arm64}.tar.gz
#   SHA256SUMS (the binaries and the packages)
#
# A package unpacks to standeside-alert/ and holds only what the server runs: the two
# binaries, the systemd units, the env template, setup.sh, install.sh and the shell
# writers. No source, no git. Install it with deploy/install.md.
set -eu
ROOT=$(cd "$(dirname "$0")/.." && pwd)
cd "$ROOT"
[ -z "$(git status --porcelain)" ] || { echo "package.sh: working tree has uncommitted changes" >&2; exit 1; }
sh build.sh >/dev/null
VERSION=$(git describe --tags --always --dirty)

FILES="deploy/alert-dispatch.service deploy/alert-dispatch.timer deploy/alert-dispatch.env.example
deploy/setup.sh deploy/install.sh
trigger/alert.sh trigger/alert-emit
trigger/systemd-exit-alert/exit-alert.sh trigger/systemd-exit-alert/exit-alert@.service"

for arch in amd64 arm64; do
  name=standeside-alert-$VERSION-linux-$arch
  stage=dist/stage-$arch/standeside-alert
  mkdir -p "$stage/bin"
  for bin in alert-dispatch alert; do
    install -m 0755 "dist/$bin-linux-$arch" "$stage/bin/$bin"
  done
  for f in $FILES; do
    mkdir -p "$stage/$(dirname "$f")"
    cp -p "$f" "$stage/$f"
  done
  echo "$VERSION" > "$stage/VERSION"
  # Keep macOS metadata and extended attributes out: GNU tar would warn about each.
  COPYFILE_DISABLE=1 tar --no-xattrs --no-mac-metadata --no-acls --uid 0 --gid 0 --uname "" --gname "" -C "dist/stage-$arch" -czf "dist/$name.tar.gz" standeside-alert
  rm -rf "dist/stage-$arch"
done

cd dist
if command -v sha256sum >/dev/null; then sha256sum ./*-linux-amd64 ./*-linux-arm64 ./*.tar.gz; else shasum -a 256 ./*-linux-amd64 ./*-linux-arm64 ./*.tar.gz; fi \
  | sed 's| \./| |' > SHA256SUMS
echo "packaged $VERSION:"
grep '\.tar\.gz$' SHA256SUMS
