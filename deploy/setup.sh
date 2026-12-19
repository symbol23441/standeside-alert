#!/bin/sh
# Server-side half of deploy/install.sh and deploy/push.sh: bring this machine
# to the deployed state of the single-program release. Running it again changes
# nothing beyond restarting the service with the current binary. Run as the
# deploy user:
#
#   sh ~/standeside-alert/deploy/setup.sh [expected-version]
#
# The work itself is done by the program: `alert install` validates the
# configuration directory, prepares the alert directory and linger (sudo only
# when missing), writes the alert.service user unit, enables boot start, starts
# the service and self-checks it. setup.sh only retires the pre-0.3.0
# deployment (the alert-dispatch.timer one-minute run of two binaries) so the
# old flow cannot race the new service, and keeps the convention that an
# expected version must match. The configuration lives in ~/standeside-alert/
# config (settings.json, channels.json, rules.json, aggregates.json,
# templates/); install never overwrites an existing file there.
# SELFTEST=1 additionally sends one selftest alert and waits for the resident
# sender to move the cursor past it.
set -eu
P=$HOME/standeside-alert
ALERT_DIR=/var/log/alerts
ALERTS=$ALERT_DIR/alerts.ndjson
STATE=$ALERT_DIR/.alert-dispatch.state
CONF=$P/config
ALERT=$P/bin/alert
UNITS=$HOME/.config/systemd/user
EXPECT=${1:-}
ME=$(id -un)

ok()   { echo "  ok    $*"; }
did()  { echo "  done  $*"; }
warn() { echo "  WARN  $*" >&2; }
die()  { echo "  FAIL  $*" >&2; exit 1; }
step() { echo "-- $*"; }

step "preflight"
[ "$(id -u)" != 0 ] || warn "running as root: works, but a normal deploy user is recommended (install.md, conventions)"
[ "$(uname -s)" = Linux ] || die "not Linux"
[ -x "$ALERT" ] || die "$ALERT missing; install a release package (deploy/install.md)"
have=$("$ALERT" --version)
# The program prints "alert <version> (alertwriter x.y.z)"; match the whole
# version, not a prefix.
case $have in "alert ${EXPECT:+$EXPECT }"*) ok "$have" ;; *) die "program is '$have', expected alert $EXPECT" ;; esac

step "retire the pre-0.3.0 timer deployment"
# The old flow ran bin/alert-dispatch once a minute from alert-dispatch.timer,
# next to an alert-dispatch.service oneshot. Both are gone from the package;
# their unit links must go too, or the old timer keeps dispatching behind the
# new service's back. exit-alert@.service is a writer helper and stays.
: "${XDG_RUNTIME_DIR:=/run/user/$(id -u)}"; export XDG_RUNTIME_DIR
if systemctl --user show-environment >/dev/null 2>&1; then
  for name in alert-dispatch.timer alert-dispatch.service; do
    if [ -e "$UNITS/$name" ] || [ -L "$UNITS/$name" ] || systemctl --user cat "$name" >/dev/null 2>&1; then
      systemctl --user stop "$name" >/dev/null 2>&1 || true
      systemctl --user disable "$name" >/dev/null 2>&1 || true
      rm -f "$UNITS/$name"
      did "$name stopped and removed"
    fi
  done
  systemctl --user daemon-reload
  ok "unit directory cleaned, systemd reloaded"
else
  warn "user systemd not reachable (log in over SSH directly as $ME, not via su/sudo); cannot retire the old timer units, continuing"
fi

step "old dispatcher cursor"
# The old oneshot dispatcher wrote a cursor file without a version field. The
# resident sender refuses to read an unversioned state file, and it must not
# guess, so move it aside once instead of letting the service fail on it. The
# content is kept; lines the old flow had already sent may be sent once more.
if [ -e "$STATE" ] && ! grep -q '"version"' "$STATE"; then
  mv "$STATE" "$STATE.pre-v03"
  did "old cursor moved to $STATE.pre-v03"
else ok "no unversioned cursor in the way"
fi

step "configuration directory"
if [ -e "$P/deploy/config" ] && [ ! -e "$CONF/channels.json" ]; then
  warn "a pre-0.3.0 configuration sits in $P/deploy/config; it is not carried over automatically - import it on the web page (基础配置 -> 导入) or copy rules.json, aggregates.json and templates/ into $CONF"
fi
ok "$CONF (created by alert install if missing)"

step "service"
# Idempotent: a fresh host is set up end to end; an installed one is verified
# and only what the unit owns is replaced. The restart afterwards matters for
# upgrades: replacing the binary leaves the old process running, and enable
# --now does not restart an active service. A restart keeps the configuration
# and the run data on disk (cursor, queues, alerts).
"$ALERT" install --config-dir "$CONF" || die "alert install failed; see its output above"
"$ALERT" restart --config-dir "$CONF" || die "alert restart failed; check: journalctl --user -u alert.service -n 20"
ok "alert.service active with $("$ALERT" --version)"

step "alert file"
[ -e "$ALERTS" ] || die "$ALERTS missing; the service should have created it (journalctl --user -u alert.service -n 20)"
[ "$(stat -c '%U %a' "$ALERTS")" = "$ME 666" ] \
  || die "$ALERTS is '$(stat -c '%U %a' "$ALERTS")', expected '$ME 666'"
ok "$ALERTS owned by $ME, 666"

if [ "${SELFTEST:-0}" = 1 ]; then
  step "selftest"
  # alert send never fails the caller, so check the effect instead of the exit:
  # the resident sender scans every 3 seconds and must move the cursor past the
  # line, with or without a channel configured.
  "$ALERT" send --file "$ALERTS" "部署自检 $EXPECT $(hostname)"
  off=""
  i=0
  while [ $i -lt 20 ]; do
    size=$(stat -c %s "$ALERTS")
    off=$(sed -n 's/.*"offset": *\([0-9]*\).*/\1/p' "$STATE" 2>/dev/null)
    [ -n "$off" ] && [ "$off" = "$size" ] && break
    i=$((i+1)); sleep 1
  done
  size=$(stat -c %s "$ALERTS")
  [ "$off" = "$size" ] || die "cursor ${off:-unset} did not reach file size $size; check: journalctl --user -u alert.service -n 20"
  did "selftest alert delivered (cursor at $off)"
fi

step "cleanup"
for d in .uv .venv; do
  if [ -e "$P/$d" ]; then rm -rf "${P:?}/$d"; did "removed $d (left over from the Python dispatcher)"; fi
done
# Only a checkout deployed by push.sh is a git repository.
[ ! -d "$P/.git" ] || [ -z "$(git -C "$P" status --porcelain)" ] || warn "tracked files changed on the server; next push will be refused"
ok "nothing else to clean"
