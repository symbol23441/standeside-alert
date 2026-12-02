#!/bin/sh
# One-command, idempotent deploy from the dev machine: sh deploy/push.sh <user>@<host>
# Pushes the source as a git checkout; for servers without source, use the release
# package instead (deploy/install.md).
#
# Works for a fresh server and for upgrades alike; running it twice leaves the
# server exactly as running it once.
#
#   1. refuse if the working tree is dirty (the binary version must match a commit)
#   2. make sure ~/standeside-alert on the server accepts pushes, then git push HEAD to its main
#      (FORCE=1 allows a non-fast-forward, for rollback)
#   3. cross-compile here, upload each binary (alert-dispatch, alert) for the server's arch
#      unless it is already identical, verify sha256, swap atomically
#   4. run deploy/setup.sh on the server: alert dir + linger (sudo only if missing), env file
#      (created once, never overwritten), unit links, daemon-reload, one dispatcher run, timer
#
# SELFTEST=1 also appends a selftest alert and checks it gets sent.
# Rollback: git checkout <old commit> && FORCE=1 sh deploy/push.sh <user>@<host>
# Host, port and key come from ~/.ssh/config as usual. One SSH connection is reused throughout.
set -eu
[ $# -eq 1 ] || { echo "usage: sh deploy/push.sh <user>@<host>" >&2; exit 2; }
TARGET=$1
ROOT=$(cd "$(dirname "$0")/.." && pwd)
cd "$ROOT"
say() { printf '\n== %s\n' "$*"; }
die() { echo "push.sh: $*" >&2; exit 1; }

[ -z "$(git status --porcelain)" ] || die "working tree has uncommitted changes; commit or stash them first"

CM=$(mktemp -d); trap 'ssh -o ControlPath="$CM/s" -O exit "$TARGET" 2>/dev/null; rm -rf "$CM"' EXIT
SSH_OPTS="-o ControlMaster=auto -o ControlPath=$CM/s -o ControlPersist=120"
rsh() { ssh $SSH_OPTS "$TARGET" "$@"; }

say "server"
ARCH=$(rsh 'uname -sm')
case $ARCH in
  "Linux x86_64") GOARCH=amd64 ;;
  "Linux aarch64") GOARCH=arm64 ;;
  *) die "unsupported server: $ARCH (need Linux x86_64 or aarch64)" ;;
esac
echo "$TARGET: $ARCH -> $GOARCH"

say "git push"
rsh '[ -d ~/standeside-alert/.git ] || git init -q -b main ~/standeside-alert
     git -C ~/standeside-alert config receive.denyCurrentBranch updateInstead'
[ "${FORCE:-0}" = 1 ] && PLUS=+ || PLUS=
GIT_SSH_COMMAND="ssh $SSH_OPTS" git push "$TARGET:standeside-alert" "${PLUS}HEAD:main"
[ "$(rsh 'git -C ~/standeside-alert rev-parse HEAD')" = "$(git rev-parse HEAD)" ] \
  || die "server checkout is not at $(git rev-parse --short HEAD)"

say "binaries"
sh build.sh >/dev/null
VERSION=$(git describe --tags --always --dirty)
for BIN in alert-dispatch alert; do
  SUM=$(grep " $BIN-linux-$GOARCH\$" dist/SHA256SUMS | cut -d' ' -f1)
  HAVE=$(rsh "sha256sum ~/standeside-alert/bin/$BIN 2>/dev/null | cut -d' ' -f1")
  if [ "$HAVE" = "$SUM" ]; then
    echo "server already has $BIN $VERSION ($GOARCH), not uploading"
    continue
  fi
  rsh 'mkdir -p ~/standeside-alert/bin'
  scp -q $SSH_OPTS "dist/$BIN-linux-$GOARCH" "$TARGET:standeside-alert/bin/$BIN.new"
  rsh sh -s -- "$BIN" "$SUM" <<'EOF'
set -eu
cd ~/standeside-alert/bin
got=$(sha256sum "$1.new" | cut -d' ' -f1)
if [ "$got" != "$2" ]; then rm -f "$1.new"; echo "checksum mismatch: $got != $2" >&2; exit 1; fi
chmod 0755 "$1.new"
"./$1.new" --version >/dev/null
mv -f "$1.new" "$1"
EOF
  echo "uploaded $BIN $VERSION ($GOARCH), checksum ok"
done

say "server setup"
# A terminal lets sudo ask for a password the first time; without one, sudo must be passwordless.
[ -t 0 ] && TTY=-t || TTY=
rsh $TTY "SELFTEST=${SELFTEST:-0} sh ~/standeside-alert/deploy/setup.sh '$VERSION'"

echo
echo "deployed $VERSION to $TARGET"
