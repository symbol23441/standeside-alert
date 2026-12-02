#!/bin/sh
# End-to-end test using the "file" channel. Run: sh tests/run.sh
set -eu
ROOT=$(cd "$(dirname "$0")/.." && pwd)
T=$(mktemp -d); trap 'rm -rf "$T"' EXIT
export ALERTS_FILE="$T/alerts.ndjson" ALERT_CHANNEL=file
# Dispatcher under test: $ALERT_DISPATCH if given (e.g. a release binary), else build one.
D=${ALERT_DISPATCH:-}
if [ -z "$D" ]; then D="$T/alert-dispatch"; (cd "$ROOT" && go build -o "$D" ./cmd/alert-dispatch); fi
SENT="$T/alerts-sent.log"
fail() { echo "FAIL: $*" >&2; exit 1; }
# Octal permission bits. GNU first: GNU `stat -f` means file-system info and prints before failing.
mode() { stat -c %a "$1" 2>/dev/null || stat -f %Lp "$1"; }

. "$ROOT/trigger/alert.sh"

# 1. concurrent writers: 20 processes x 200 lines, no interleaving
for p in $(seq 1 20); do
  ( i=0; while [ $i -lt 200 ]; do alert_emit "{\"src\":\"w$p\",\"n\":$i,\"pad\":\"$(printf '%0400d' 0)\"}"; i=$((i+1)); done ) &
done; wait
[ "$(wc -l < "$ALERTS_FILE")" -eq 4000 ] || fail "line count"
python3 -c 'import sys,json; [json.loads(l) for l in open(sys.argv[1])]' "$ALERTS_FILE" || fail "interleaved/corrupt lines"

# 2. dispatch in batches, order preserved
ALERT_BATCH_MAX=1500 "$D" 2>/dev/null
[ "$(wc -l < "$SENT")" -eq 1500 ] || fail "batch 1"
ALERT_BATCH_MAX=1000 "$D" 2>/dev/null; [ "$(wc -l < "$SENT")" -eq 2500 ] || fail "batch 2"; "$D" 2>/dev/null; "$D" 2>/dev/null; "$D" 2>/dev/null
cmp "$ALERTS_FILE" "$SENT" || fail "sent != source after drain"

# 3. partial line is held, then sent as [unparsable] once completed badly
printf '{"src":"half"' >> "$ALERTS_FILE"
"$D" 2>/dev/null
[ "$(wc -l < "$SENT")" -eq 4000 ] || fail "partial line was sent"
printf 'garbage}\n' >> "$ALERTS_FILE"
"$D" 2>/dev/null
tail -1 "$SENT" | grep -q '^\[unparsable\] {"src":"half"garbage}$' || fail "unparsable marking"

# 4. send failure stops the run and resumes without duplicates
alert_emit '{"n":"a"}'; alert_emit '{"n":"b"}'; alert_emit '{"n":"c"}'
chmod 000 "$SENT"
if "$D" 2>/dev/null; then fail "expected non-zero exit on send failure"; fi
chmod 644 "$SENT"
"$D" 2>/dev/null
[ "$(tail -3 "$SENT" | tr -d '\n')" = '{"n":"a"}{"n":"b"}{"n":"c"}' ] || fail "resume after failure"
grep -q '"consecutive_failures": 0' "$T/.alert-dispatch.state" || fail "failure counter reset"

# 5. rename rotation: lines in old inode after cursor are drained first
alert_emit '{"n":"old-tail"}'
mv "$ALERTS_FILE" "$ALERTS_FILE.1"
alert_emit '{"n":"new-head"}'
"$D" 2>/dev/null
[ "$(tail -2 "$SENT" | tr -d '\n')" = '{"n":"old-tail"}{"n":"new-head"}' ] || fail "rename rotation"

# 6. copytruncate: shrunk file rereads from 0
: > "$ALERTS_FILE"
alert_emit '{"n":"after-trunc"}'
"$D" 2>/dev/null
[ "$(tail -1 "$SENT")" = '{"n":"after-trunc"}' ] || fail "copytruncate"

# 7. self-alert after N consecutive failures
chmod 000 "$SENT"; alert_emit '{"n":"stuck"}'
i=0; while [ $i -lt 3 ]; do ALERT_FAIL_ALERT_AFTER=3 "$D" 2>/dev/null || true; i=$((i+1)); done
chmod 644 "$SENT"
grep -q '"kind": "dispatch_failing"' "$ALERTS_FILE" || fail "self alert"
"$D" 2>/dev/null
grep -q 'dispatch_failing' "$SENT" || fail "self alert delivered"



# 8. built-in rotation: yesterday's file is renamed after drain, writers continue, archive pruned
"$D" 2>/dev/null
touch -t "$(date -u -v-1d +%Y%m%d%H%M 2>/dev/null || date -u -d yesterday +%Y%m%d%H%M)" "$ALERTS_FILE"
ALERT_CHANNEL=file "$D" 2>/dev/null
ls "$T" | grep -q '^alerts.ndjson\.[0-9-]*\(\.gz\)\?$' || fail "daily rotation did not rename"
[ -e "$ALERTS_FILE" ] && [ ! -s "$ALERTS_FILE" ] || fail "alerts file not recreated empty after rotation"
[ "$(mode "$ALERTS_FILE")" = 666 ] || fail "recreated alerts file not 0666"
alert_emit '{"n":"post-rotate"}'
"$D" 2>/dev/null
[ "$(tail -1 "$SENT")" = '{"n":"post-rotate"}' ] || fail "write after rotation not delivered"
ls "$T" | grep -q '^alerts.ndjson\.[0-9-]*\.gz$' || fail "old archive not compressed"
old="$T/alerts.ndjson.2000-01-01"; : > "$old"; touch -t 200001010000 "$old"
"$D" 2>/dev/null
[ ! -e "$old" ] || fail "expired archive not pruned"
# 9. a writer-created file with a restrictive umask is repaired to 0666
chmod 644 "$ALERTS_FILE"
"$D" 2>/dev/null
[ "$(mode "$ALERTS_FILE")" = 666 ] || fail "mode not repaired to 0666"

echo "all tests passed"
