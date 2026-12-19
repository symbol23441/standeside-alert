#!/bin/sh
# Release acceptance for the v0.3.0 single-program release. Run: sh tests/test_release.sh
#
# Everything runs in isolated temporary directories with fictional, desensitized
# values: no real server, no real channel, no real install, no push. Verifies:
#
#   1. sh build.sh: the single alert binary (built from cmd/alert-dispatch) for
#      macOS/Linux amd64/arm64, packages and checksums, no old alert-dispatch artifact
#   2. the native binary: --version, help, unknown command, Linux-only service commands
#   3. a package unpacks to a usable standeside-alert/ tree, old flow files gone
#   4. deploy/install.sh copies into a fake HOME and stops at the Linux preflight
#      - it never performs a real install on this machine
#   5. the single program in isolation: local start, send (text, JSON, stdin),
#      cursor state, restart keeps the data, the web serves the config page
#   6. the standalone web: serves, consumes nothing, reports a taken port with
#      the --port hint and opens no browser for it
#   7. deploy/push.sh refuses to run dirty and makes no connection in this test
#
# Needs Go on PATH (the same one build.sh uses), python3, curl.
set -eu
ROOT=$(cd "$(dirname "$0")/.." && pwd)
cd "$ROOT"
T=$(mktemp -d "${TMPDIR:-/tmp}/alert-release.XXXXXX")
cleanup() {
  if [ -f "$T/pids" ]; then
    while read -r pid; do kill "$pid" 2>/dev/null || true; done < "$T/pids"
  fi
  rm -rf "$T"
}
trap cleanup EXIT
fail() { echo "FAIL: $*" >&2; exit 1; }
say() { printf '\n== %s\n' "$*"; }
command -v go >/dev/null || fail "go not on PATH"
command -v python3 >/dev/null || fail "python3 not found"
command -v curl >/dev/null || fail "curl not found"

# Shim for the platform browser opener: record and do nothing, so the web
# tests never open a real browser and can still count the attempts.
SHIM="$T/shim"; mkdir -p "$SHIM"
printf '#!/bin/sh\necho open "$*" >> %s/opened\nexit 0\n' "\"$T\"" > "$SHIM/open"
chmod 0755 "$SHIM/open"
: > "$T/opened"
PATH="$SHIM:$PATH"
export PATH

freeport() { python3 -c 'import socket; s=socket.socket(); s.bind(("127.0.0.1",0)); print(s.getsockname()[1]); s.close()'; }
wait_for() { # wait_for <file> <pattern> [seconds]
  i=0
  while [ "$i" -lt "${3:-15}" ]; do
    if [ -e "$1" ] && grep -q "$2" "$1" 2>/dev/null; then return 0; fi
    i=$((i+1)); sleep 1
  done
  return 1
}
mode() { stat -c %a "$1" 2>/dev/null || stat -f %Lp "$1"; }
magic() { head -c 4 "$1" | od -An -tx1 | tr -d ' \n'; }

say "1. build"
sh build.sh >"$T/build.log" 2>&1 || { cat "$T/build.log"; fail "sh build.sh"; }
VERSION=$(git describe --tags --always --dirty)
for f in alert-darwin-amd64 alert-darwin-arm64 alert-linux-amd64 alert-linux-arm64 \
         standeside-alert-$VERSION-darwin-amd64.tar.gz standeside-alert-$VERSION-darwin-arm64.tar.gz \
         standeside-alert-$VERSION-linux-amd64.tar.gz standeside-alert-$VERSION-linux-arm64.tar.gz; do
  [ -f "dist/$f" ] || { cat "$T/build.log"; fail "dist/$f missing"; }
done
if ls dist/alert-dispatch* >/dev/null 2>&1; then fail "dist still carries an alert-dispatch artifact"; fi
[ "$(wc -l < dist/SHA256SUMS | tr -d ' ')" -eq 8 ] || fail "SHA256SUMS should list 8 artifacts"
(cd dist && shasum -a 256 -c SHA256SUMS >/dev/null) || fail "checksum mismatch in dist"
[ "$(magic dist/alert-linux-amd64)" = 7f454c46 ] || fail "linux-amd64 is not ELF"
[ "$(magic dist/alert-linux-arm64)" = 7f454c46 ] || fail "linux-arm64 is not ELF"
[ "$(magic dist/alert-darwin-amd64)" = cffaedfe ] || fail "darwin-amd64 is not Mach-O"
[ "$(magic dist/alert-darwin-arm64)" = cffaedfe ] || fail "darwin-arm64 is not Mach-O"

case $(uname -m) in
  arm64|aarch64) NA=darwin-arm64 ;;
  x86_64) NA=darwin-amd64 ;;
  *) fail "unsupported host arch: $(uname -m)" ;;
esac
NATIVE=dist/alert-$NA

say "2. native binary"
"$NATIVE" --version | grep -q "^alert $VERSION (alertwriter" || fail "--version output"
"$NATIVE" help | grep -q "alert send" || fail "help misses send"
"$NATIVE" help | grep -q "alert install" || fail "help misses install"
if "$NATIVE" no-such-command >/dev/null 2>"$T/err"; then fail "unknown command accepted"; fi
grep -q "unknown command" "$T/err" || fail "unknown command not reported"
if "$NATIVE" restart >/dev/null 2>"$T/err"; then fail "alert restart ran on macOS"; fi
grep -q "Linux" "$T/err" || fail "restart must say it needs Linux (macOS runs the foreground)"

say "3. package layout"
mkdir "$T/unpack"
tar -xzf "dist/standeside-alert-$VERSION-$NA.tar.gz" -C "$T/unpack"
S="$T/unpack/standeside-alert"
[ "$(cat "$S/VERSION")" = "$VERSION" ] || fail "package VERSION mismatch"
[ -x "$S/bin/alert" ] || fail "package bin/alert missing or not executable"
[ "$("$S/bin/alert" --version)" = "$("$NATIVE" --version)" ] || fail "package program reports another version"
for f in deploy/install.sh deploy/setup.sh trigger/alert.sh trigger/alert-emit \
         trigger/systemd-exit-alert/exit-alert.sh trigger/systemd-exit-alert/exit-alert@.service; do
  [ -f "$S/$f" ] || fail "package misses $f"
done
for f in bin/alert-dispatch deploy/alert-dispatch.service deploy/alert-dispatch.timer \
         deploy/alert-dispatch.env.example; do
  [ ! -e "$S/$f" ] || fail "package still carries the old $f"
done
if tar -tzf "dist/standeside-alert-$VERSION-$NA.tar.gz" | grep -qv '^standeside-alert/'; then
  fail "archive has entries outside standeside-alert/"
fi

say "4. install script (isolated fake HOME, no real install)"
mkdir -p "$T/home1"
if HOME="$T/home1" sh "$S/deploy/install.sh" >"$T/install.log" 2>&1; then
  cat "$T/install.log"; fail "install.sh finished on macOS; it must stop at the Linux preflight"
fi
grep -q "installed $VERSION into $T/home1/standeside-alert" "$T/install.log" \
  || fail "install.sh did not copy into the fake HOME (see $T/install.log)"
grep -q "not Linux" "$T/install.log" || fail "install.sh did not stop at the Linux preflight"
grep -qi "sudo" "$T/install.log" && fail "install.sh attempted privileged steps on macOS"
[ -x "$T/home1/standeside-alert/bin/alert" ] || fail "fake HOME misses the program"

say "5. single program: local start, send, restart keeps data"
APP="$T/app"; mkdir -p "$APP/bin" "$APP/config" "$APP/data"
cp "$NATIVE" "$APP/bin/alert"; chmod 0755 "$APP/bin/alert"
ALERT="$APP/bin/alert"
PORT1=$(freeport)
printf '{"web_listen": "127.0.0.1:%s"}\n' "$PORT1" > "$APP/config/settings.json"
# A local file channel only: delivery lands next to the alerts file, no
# network, no credentials.
cat > "$APP/config/channels.json" <<'EOF'
{"next_id": 2, "channels": [{"id": 1, "name": "local-file", "type": "file"}]}
EOF
export ALERTS_FILE="$APP/data/alerts.ndjson"

"$ALERT" --config-dir "$APP/config" >"$T/app.log" 2>&1 &
APP_PID=$!; echo "$APP_PID" >> "$T/pids"
wait_for "$T/app.log" "local mode" || { cat "$T/app.log"; fail "local start printed no banner"; }
grep -q "web: serving http://127.0.0.1:$PORT1" "$T/app.log" || fail "local start did not serve the web"
curl -sf "http://127.0.0.1:$PORT1/" > "$T/page.html" || fail "local web did not answer"
[ -s "$T/page.html" ] && grep -qi '<html' "$T/page.html" || fail "local web page is not HTML"
[ "$(mode "$ALERTS_FILE")" = 666 ] || fail "alerts file is not 0666"

"$ALERT" send "hello-release-v030" >"$T/send.log" 2>&1 || { cat "$T/send.log"; fail "send text"; }
wait_for "$APP/data/alerts-sent.log" "hello-release-v030" \
  || { cat "$T/app.log"; fail "resident did not deliver the text alert"; }
grep -q '"message": *.*hello-release-v030' "$APP/data/alerts-sent.log" \
  || fail "text alert was not wrapped as an object with a message"

"$ALERT" send '{"kind":"probe","n":"one"}' >/dev/null 2>&1
wait_for "$APP/data/alerts-sent.log" '"kind":"probe","n":"one"' \
  || fail "structured alert lost its business fields"

printf 'stdin-line-v030\n' | "$ALERT" send >/dev/null 2>&1
wait_for "$APP/data/alerts-sent.log" "stdin-line-v030" || fail "stdin alert not delivered"

[ "$(wc -l < "$ALERTS_FILE" | tr -d ' ')" -eq 3 ] || fail "alerts file should hold 3 lines"
[ "$(wc -l < "$APP/data/alerts-sent.log" | tr -d ' ')" -eq 3 ] || fail "sent log should hold 3 lines"
grep -q '"version":1' "$APP/data/.alert-dispatch.state" || fail "state file is not a versioned one"
i=0
while [ $i -lt 15 ]; do
  off=$(sed -n 's/.*"offset": *\([0-9]*\).*/\1/p' "$APP/data/.alert-dispatch.state" 2>/dev/null)
  [ -n "$off" ] && [ "$off" = "$(wc -c < "$ALERTS_FILE" | tr -d ' ')" ] && break
  i=$((i+1)); sleep 1
done
[ -n "$off" ] && [ "$off" = "$(wc -c < "$ALERTS_FILE" | tr -d ' ')" ] \
  || fail "cursor never reached the file size"

kill -TERM "$APP_PID"
wait "$APP_PID" || fail "local run did not exit 0 after SIGTERM"
grep -q "stopping (" "$T/app.log" || fail "no clean stop message"

# Upgrade step: replace the program file, start again on the same config and
# data. The cursor must survive, old lines must not be sent again.
cp -f "$NATIVE" "$APP/bin/alert.new"; mv -f "$APP/bin/alert.new" "$APP/bin/alert"
"$ALERT" --config-dir "$APP/config" >"$T/app2.log" 2>&1 &
APP_PID=$!; echo "$APP_PID" >> "$T/pids"
wait_for "$T/app2.log" "local mode" || { cat "$T/app2.log"; fail "restart: no banner"; }
"$ALERT" send "after-restart-v030" >/dev/null 2>&1
wait_for "$APP/data/alerts-sent.log" "after-restart-v030" \
  || { cat "$T/app2.log"; fail "restart: new alert not delivered"; }
[ "$(grep -c 'hello-release-v030' "$APP/data/alerts-sent.log")" -eq 1 ] \
  || fail "restart re-sent old alerts: the cursor was not preserved"
[ "$(wc -l < "$APP/data/alerts-sent.log" | tr -d ' ')" -eq 4 ] || fail "sent log count after restart"
curl -sf "http://127.0.0.1:$PORT1/" >/dev/null || fail "web not serving after restart"

# Stop the sender: the next section needs a process that consumes nothing.
kill -TERM "$APP_PID"
wait "$APP_PID" || fail "local run did not exit 0 after SIGTERM (second)"

say "6. standalone web"
PORT2=$(freeport)
"$ALERT" web --config-dir "$APP/config" --port "$PORT2" >"$T/web.log" 2>&1 &
WEB_PID=$!; echo "$WEB_PID" >> "$T/pids"
wait_for "$T/web.log" "web: serving" || { cat "$T/web.log"; fail "standalone web did not start"; }
curl -sf "http://127.0.0.1:$PORT2/" > "$T/web.html" || fail "standalone web did not answer"
[ -s "$T/web.html" ] || fail "standalone web page empty"

# The standalone web consumes nothing: with no sender running, a sent alert
# waits in the file.
before=$(wc -l < "$APP/data/alerts-sent.log" | tr -d ' ')
"$ALERT" send "web-eats-nothing-v030" >/dev/null 2>&1
[ "$(wc -l < "$ALERTS_FILE" | tr -d ' ')" -eq 5 ] || fail "send during standalone web did not append"
sleep 6
[ "$(wc -l < "$APP/data/alerts-sent.log" | tr -d ' ')" = "$before" ] \
  || fail "the standalone web consumed alerts; it must not"

# The sender picks the waiting line up again the moment it runs.
"$ALERT" --config-dir "$APP/config" --web off >"$T/app3.log" 2>&1 &
APP_PID=$!; echo "$APP_PID" >> "$T/pids"
wait_for "$APP/data/alerts-sent.log" "web-eats-nothing-v030" \
  || { cat "$T/app3.log"; fail "the waiting alert was not delivered once a sender ran"; }
kill -TERM "$APP_PID"
wait "$APP_PID" || fail "local run did not exit 0 after SIGTERM (third)"

# A taken port is reported with the --port hint, exits non-zero and opens no browser.
opened_before=$(wc -l < "$T/opened" | tr -d ' ')
if "$ALERT" web --config-dir "$APP/config" --port "$PORT2" >"$T/web2.log" 2>&1; then
  fail "a second web on a taken port exited 0"
fi
grep -q -- "--port" "$T/web2.log" || fail "taken-port error misses the --port hint"
[ "$(wc -l < "$T/opened" | tr -d ' ')" = "$opened_before" ] || fail "the taken-port run opened a browser"

kill -TERM "$WEB_PID"
wait "$WEB_PID" || fail "standalone web did not exit 0 after SIGTERM"
grep -q "web: stopping" "$T/web.log" || fail "standalone web did not stop cleanly"

say "7. push script (isolated, no connection)"
if sh deploy/push.sh >"$T/push1.log" 2>&1; then fail "push.sh without arguments must refuse"; fi
grep -q "usage" "$T/push1.log" || fail "push.sh usage message missing"
# The dirty-tree refusal happens before any SSH: try it in a throwaway repo.
PR="$T/pushrepo"; mkdir -p "$PR/deploy"
cp deploy/push.sh "$PR/deploy/push.sh"
cp go.mod "$PR/go.mod"
git -C "$PR" init -q
git -C "$PR" add deploy/push.sh go.mod
git -C "$PR" -c user.name=release-test -c user.email=release-test@example.com commit -qm "release test base" >/dev/null
echo dirty > "$PR/dirty.txt"
if sh "$PR/deploy/push.sh" deploy@example.org >/dev/null 2>"$T/push2.log"; then
  fail "push.sh accepted a dirty tree"
fi
grep -q "uncommitted changes" "$T/push2.log" || fail "dirty-tree refusal message missing"

say "syntax"
for f in build.sh deploy/install.sh deploy/setup.sh deploy/push.sh deploy/package.sh \
         tests/run.sh tests/test_release.sh trigger/alert.sh trigger/alert-emit; do
  sh -n "$f" || fail "syntax error in $f"
done

echo "release tests passed"
