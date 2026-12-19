#!/bin/sh
# Install an unpacked release package into ~/standeside-alert, then run
# setup.sh, which brings the alert.service user service to the deployed state
# (via the program's own `alert install`). Run as the deploy user from the
# unpacked package:
#
#   sh standeside-alert/deploy/install.sh
#
# Every file of the package replaces its counterpart by rename, so a run that
# starts meanwhile sees the old file or the new one, never half of one. Files
# the package does not carry (the config/ directory, the alerts and cursor
# files) are left alone: an upgrade replaces the program and keeps the
# configuration and the run data. SELFTEST=1 is passed on to setup.sh.
set -eu
SRC=$(cd "$(dirname "$0")/.." && pwd)
P=$HOME/standeside-alert
die() { echo "install.sh: $*" >&2; exit 1; }
[ -f "$SRC/VERSION" ] || die "$SRC is not an unpacked package (no VERSION)"
[ "$SRC" != "$P" ] || die "run it from the unpacked package, not from $P"
VERSION=$(cat "$SRC/VERSION")

cd "$SRC"
find . -type f | while read -r f; do
  f=${f#./}
  mkdir -p "$P/$(dirname "$f")"
  cp -p "$f" "$P/$f.new"
  mv -f "$P/$f.new" "$P/$f"
done
echo "installed $VERSION into $P"

exec env SELFTEST="${SELFTEST:-0}" sh "$P/deploy/setup.sh" "$VERSION"
