#!/bin/sh
# Build the release packages from a clean tree. Run on the dev machine:
# sh deploy/package.sh
#
# The work is done by build.sh (binaries, packages, checksums); this wrapper
# only refuses to package a tree with uncommitted changes, because the version
# and the checksums must describe a commit, and points at the result.
#
# Output in dist/ (see build.sh):
#   standeside-alert-<version>-{darwin,linux}-{amd64,arm64}.tar.gz
#   SHA256SUMS
set -eu
ROOT=$(cd "$(dirname "$0")/.." && pwd)
cd "$ROOT"
[ -z "$(git status --porcelain)" ] || { echo "package.sh: working tree has uncommitted changes" >&2; exit 1; }
VERSION=$(git describe --tags --always --dirty)
sh build.sh >/dev/null
echo "packaged $VERSION:"
ls dist/*.tar.gz
