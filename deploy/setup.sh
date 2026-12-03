#!/bin/sh
# Server-side half of deploy/install.sh and deploy/push.sh. Brings this machine to the deployed state from
# whatever state it is in; running it again changes nothing. Run as the deploy user:
#
#   sh ~/standeside-alert/deploy/setup.sh [expected-version]
#
# Uses sudo only when /var/log/alerts or linger is not yet right (install.md step 2).
# Running as root works but only warns: a normal deploy user is recommended.
# Never overwrites deploy/alert-dispatch.env once it exists; only adds ALERT_RULES to it
# when the file has no ALERT_RULES line, pointing at deploy/rules.json.
# SELFTEST=1 additionally appends a selftest alert and checks it is sent.
set -eu
P=$HOME/standeside-alert
ALERT_DIR=/var/log/alerts
ALERTS=$ALERT_DIR/alerts.ndjson
STATE=$ALERT_DIR/.alert-dispatch.state
UNITS=$HOME/.config/systemd/user
ENV=$P/deploy/alert-dispatch.env
RULES=$P/deploy/rules.json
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
for c in flock sha256sum systemctl loginctl; do
  command -v $c >/dev/null || die "$c not found (flock is in util-linux)"
done
v=$(systemctl --version | awk 'NR==1{print $2}')
[ "${v%%[!0-9]*}" -ge 240 ] || die "systemd $v is older than 240"
: "${XDG_RUNTIME_DIR:=/run/user/$(id -u)}"; export XDG_RUNTIME_DIR
systemctl --user show-environment >/dev/null 2>&1 \
  || die "user systemd not reachable (log in over SSH directly as $ME, not via su/sudo)"
fs=$(stat -f -c %T /var/log)
case $fs in nfs*|cifs|smb*|fuse*) die "/var/log is on $fs; the alert file needs a local file system" ;; esac
ok "$ME, systemd $v, /var/log on $fs"

step "alert directory and linger (sudo only if needed)"
dir_ok() { [ "$(stat -c '%U %a' $ALERT_DIR 2>/dev/null)" = "$ME 755" ]; }
linger_ok() { [ "$(loginctl show-user "$ME" -p Linger --value 2>/dev/null)" = yes ]; }
# As root, run the command directly: sudo may not be installed and is not needed.
as_root() { if [ "$(id -u)" = 0 ]; then "$@"; else sudo "$@"; fi; }
need_sudo() { [ "$(id -u)" = 0 ] || sudo -n true 2>/dev/null || echo "  sudo needs $ME's password for: $*"; }
if dir_ok; then ok "$ALERT_DIR owned by $ME, 755"; else
  need_sudo "create $ALERT_DIR"
  as_root install -d -o "$ME" -g "$(id -gn)" -m 0755 $ALERT_DIR \
    || die "need: sudo install -d -o $ME -g $(id -gn) -m 0755 $ALERT_DIR"
  dir_ok || die "$ALERT_DIR still not '$ME 755'"
  did "$ALERT_DIR owned by $ME, 755"
fi
if linger_ok; then ok "linger enabled"; else
  need_sudo "enable linger"
  as_root loginctl enable-linger "$ME" || die "need: sudo loginctl enable-linger $ME"
  linger_ok || die "linger still off"
  did "linger enabled"
fi

step "binary"
[ -x "$P/bin/alert-dispatch" ] || die "$P/bin/alert-dispatch missing; install a package (deploy/install.md)"
have=$("$P/bin/alert-dispatch" --version)
[ -z "$EXPECT" ] || [ "$have" = "alert-dispatch $EXPECT" ] || die "binary is '$have', expected $EXPECT"
ok "$have"
[ -x "$P/bin/alert" ] || die "$P/bin/alert missing; install a package (deploy/install.md)"
have=$("$P/bin/alert" --version)
# The CLI prints "alert <version> (alertwriter x.y.z)"; match the whole version, not a prefix.
case $have in "alert ${EXPECT:+$EXPECT }"*) ok "$have" ;; *) die "alert CLI is '$have', expected $EXPECT" ;; esac

step "configuration"
if [ -e "$ENV" ]; then ok "alert-dispatch.env exists, left as is"; else
  install -m 0600 "$P/deploy/alert-dispatch.env.example" "$ENV"
  did "alert-dispatch.env created from the template"
fi
chmod 0600 "$ENV"
# The dispatcher and --web read rules from ALERT_RULES. An env file without the line gets
# one, as an absolute path: systemd's EnvironmentFile expands neither ~ nor $HOME.
# A line that is there, even empty, is the person's choice and is left alone.
if grep -q '^ALERT_RULES=' "$ENV"; then ok "ALERT_RULES set in alert-dispatch.env"; else
  printf '\n# Added by deploy/setup.sh; templates live in deploy/templates next to it\nALERT_RULES=%s\n' "$RULES" >> "$ENV"
  did "ALERT_RULES=$RULES added to alert-dispatch.env"
fi
# A rules file that does not exist stops the dispatcher, so the default one starts empty.
if [ "$(sed -n 's/^ALERT_RULES=//p' "$ENV" | tail -1)" = "$RULES" ]; then
  mkdir -p "$P/deploy/templates"
  if [ -e "$RULES" ]; then ok "rules.json exists, left as is"; else
    echo '[]' > "$RULES"
    did "rules.json created with no rules (alerts go out as written)"
  fi
fi
ch=$(sed -n 's/^ALERT_CHANNEL=//p' "$ENV" | tail -1)
if [ -n "$ch" ]; then ok "channel: $ch"; else
  warn "ALERT_CHANNEL is empty: alerts are kept in $ALERTS but sent nowhere; add a channel (install.md step 5)"
fi

step "systemd units"
mkdir -p "$UNITS"
for f in deploy/alert-dispatch.service deploy/alert-dispatch.timer trigger/systemd-exit-alert/exit-alert@.service; do
  name=${f##*/}
  if [ "$(readlink "$UNITS/$name" 2>/dev/null)" = "$P/$f" ]; then ok "$name linked"; continue; fi
  if [ -e "$UNITS/$name" ] && [ ! -L "$UNITS/$name" ]; then
    die "$UNITS/$name is a regular file; move it away, then rerun"
  fi
  ln -sfn "$P/$f" "$UNITS/$name"   # what `systemctl --user link` does
  did "$name linked"
done
systemctl --user daemon-reload
did "daemon-reload"

step "dispatcher"
dispatch() {
  systemctl --user start alert-dispatch.service \
    || die "alert-dispatch.service failed; journalctl --user -u alert-dispatch.service -n 20"
}
# Oneshot run: creates the alert file with 0666 and sends whatever is pending.
dispatch
[ "$(stat -c '%U %a' "$ALERTS")" = "$ME 666" ] \
  || die "$ALERTS is '$(stat -c '%U %a' "$ALERTS")', expected '$ME 666'; see deploy/install.md, troubleshooting"
ok "$ALERTS owned by $ME, 666"
if [ "${SELFTEST:-0}" = 1 ]; then
  printf '{"ts":"%s","src":"deploy","kind":"selftest","msg":"部署自检 %s %s"}\n' \
    "$(date -u +%Y-%m-%dT%H:%M:%SZ)" "$(hostname)" "$EXPECT" >> "$ALERTS"
  dispatch
  did "selftest alert appended and dispatched"
fi
size=$(stat -c %s "$ALERTS")
off=$(sed -n 's/.*"offset": *\([0-9]*\).*/\1/p' "$STATE" 2>/dev/null)
if [ "$off" != "$size" ]; then
  warn "cursor $off != file size $size: the channel is failing or a backlog remains; deploy continues"
  warn "check: journalctl --user -u alert-dispatch.service -n 20"
elif grep -q '"retry"' "$STATE" 2>/dev/null; then
  warn "lines waiting for retry: a channel is failing; deploy continues"
  warn "check: journalctl --user -u alert-dispatch.service -n 20"
else ok "all pending alerts sent (cursor at $off)"; fi

step "timer"
systemctl --user enable --now alert-dispatch.timer >/dev/null 2>&1
[ "$(systemctl --user is-enabled alert-dispatch.timer)" = enabled ] || die "timer not enabled"
[ "$(systemctl --user is-active alert-dispatch.timer)" = active ] || die "timer not active"
ok "alert-dispatch.timer enabled and active"

step "cleanup"
for d in .uv .venv; do
  if [ -e "$P/$d" ]; then rm -rf "${P:?}/$d"; did "removed $d (left over from the Python dispatcher)"; fi
done
# Only a checkout deployed by push.sh is a git repository.
[ ! -d "$P/.git" ] || [ -z "$(git -C "$P" status --porcelain)" ] || warn "tracked files changed on the server; next push will be refused"
ok "nothing else to clean"
