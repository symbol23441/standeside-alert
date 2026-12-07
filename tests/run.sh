#!/bin/sh
# End-to-end test using the "file" channel. Run: sh tests/run.sh
set -eu
ROOT=$(cd "$(dirname "$0")/.." && pwd)
T=$(mktemp -d); trap 'rm -rf "$T"' EXIT
export ALERTS_FILE="$T/alerts.ndjson" ALERT_CHANNEL=file
# No backoff wait, so the next run retries at once.
export ALERT_RETRY_BACKOFF_SEC=0
# Dispatcher under test: $ALERT_DISPATCH if given (e.g. a release binary), else build one.
D=${ALERT_DISPATCH:-}
if [ -z "$D" ]; then D="$T/alert-dispatch"; (cd "$ROOT" && go build -o "$D" ./cmd/alert-dispatch); fi
SENT="$T/alerts-sent.log"
fail() { echo "FAIL: $*" >&2; exit 1; }
# Octal permission bits. GNU first: GNU `stat -f` means file-system info and prints before failing.
mode() { stat -c %a "$1" 2>/dev/null || stat -f %Lp "$1"; }
# Make the file channel fail and recover. A directory in place of the sent log fails the
# write even for root, which chmod 000 would not stop.
# The saved copy must not be named alerts-sent.log.*: housekeeping treats those as archives.
break_sent() { mv "$SENT" "$T/sent.saved"; mkdir "$SENT"; }
fix_sent() { rmdir "$SENT"; mv "$T/sent.saved" "$SENT"; }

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

# 4. send failure queues the lines for retry; the next run delivers them in order, no duplicates
alert_emit '{"n":"a"}'; alert_emit '{"n":"b"}'; alert_emit '{"n":"c"}'
break_sent
if "$D" 2>/dev/null; then fail "expected non-zero exit on send failure"; fi
fix_sent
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
break_sent; alert_emit '{"n":"stuck"}'
i=0; while [ $i -lt 3 ]; do ALERT_FAIL_ALERT_AFTER=3 "$D" 2>/dev/null || true; i=$((i+1)); done
fix_sent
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

# 10. two channels: only the failed one is retried, the other gets each line once
EXEC_LOG="$T/exec.log"
export ALERT_EXEC_COMMAND="[ ! -e '$T/exec-down' ] && cat >> '$EXEC_LOG'"
touch "$T/exec-down"; alert_emit '{"n":"m1"}'
if ALERT_CHANNEL=file,exec "$D" 2>/dev/null; then fail "expected non-zero exit when one channel fails"; fi
[ "$(tail -1 "$SENT")" = '{"n":"m1"}' ] || fail "healthy channel held up"
grep -q '"retry": {"exec"' "$T/.alert-dispatch.state" || fail "failed line not queued for exec"
rm "$T/exec-down"; alert_emit '{"n":"m2"}'
ALERT_CHANNEL=file,exec "$D" 2>/dev/null || fail "run after recovery"
[ "$(tr -d '\n' < "$EXEC_LOG")" = '{"n":"m1"}{"n":"m2"}' ] || fail "exec retry order"
[ "$(grep -c '"n":"m1"' "$SENT")" -eq 1 ] || fail "healthy channel got a duplicate"
grep -q '"retry"' "$T/.alert-dispatch.state" && fail "retry queue not emptied"

# 11. retry cap: after ALERT_RETRY_MAX attempts the line is dropped and later lines flow
break_sent; alert_emit '{"n":"doomed"}'
ALERT_RETRY_MAX=2 "$D" 2>/dev/null || true
ALERT_RETRY_MAX=2 "$D" 2>/dev/null || true
fix_sent; alert_emit '{"n":"after-cap"}'
ALERT_RETRY_MAX=2 "$D" 2>/dev/null || fail "run after cap"
[ "$(tail -1 "$SENT")" = '{"n":"after-cap"}' ] || fail "line after cap not delivered"
grep -q doomed "$SENT" && fail "dropped line was delivered"

# 12. ALERT_RULES config error: the run fails before sending and the cursor stays put
RULES="$T/rules"; mkdir -p "$RULES/templates"
echo '[{"action":"render","template":"missing.tmpl"}]' > "$RULES/rules.json"
alert_emit '{"n":"held"}'
cp "$T/.alert-dispatch.state" "$T/state.before"
if ALERT_RULES="$RULES/rules.json" "$D" 2>/dev/null; then fail "bad ALERT_RULES accepted"; fi
cmp -s "$T/.alert-dispatch.state" "$T/state.before" || fail "cursor moved despite config error"
grep -q '"n":"held"' "$SENT" && fail "line sent despite config error"

# 13. valid rules: the file channel records the rendered message
printf '[${n}]' > "$RULES/templates/missing.tmpl"
ALERT_RULES="$RULES/rules.json" "$D" 2>/dev/null || fail "run with valid rules"
[ "$(tail -1 "$SENT")" = '[held]' ] || fail "file channel did not record the rendered message"

# 14. a filter rule keeps the alert out of every channel, the file channel included
echo '[{"when": "kind=\"heartbeat\"", "action": "filter"}]' > "$RULES/rules.json"
alert_emit '{"kind":"heartbeat","n":"quiet"}'
ALERT_RULES="$RULES/rules.json" "$D" 2>/dev/null || fail "run with a filter rule"
grep -q quiet "$SENT" && fail "file channel recorded a filtered alert"
"$D" 2>/dev/null || fail "run after a filtered alert"
grep -q quiet "$SENT" && fail "filtered alert was sent on the next run"

# 15. a bad ALERT_TZ fails at startup, before the cursor moves, even with no rules
alert_emit '{"n":"tz-held"}'
cp "$T/.alert-dispatch.state" "$T/state.before"
if ALERT_TZ=Not/AZone "$D" 2>/dev/null; then fail "bad ALERT_TZ accepted"; fi
cmp -s "$T/.alert-dispatch.state" "$T/state.before" || fail "cursor moved despite bad ALERT_TZ"
grep -q '"n":"tz-held"' "$SENT" && fail "line sent despite bad ALERT_TZ"
"$D" 2>/dev/null || fail "run after the bad timezone"
[ "$(tail -1 "$SENT")" = '{"n":"tz-held"}' ] || fail "line not delivered once the timezone was fixed"

# 16. a bad ALERT_VOICE_MATCH fails at startup, before the cursor moves
alert_emit '{"n":"voice-held"}'
cp "$T/.alert-dispatch.state" "$T/state.before"
if ALERT_CHANNEL=tencentvms ALERT_VOICE_MATCH='kind="unterminated' "$D" 2>/dev/null; then fail "bad ALERT_VOICE_MATCH accepted"; fi
cmp -s "$T/.alert-dispatch.state" "$T/state.before" || fail "cursor moved despite bad ALERT_VOICE_MATCH"
grep -q '"n":"voice-held"' "$SENT" && fail "line sent despite bad ALERT_VOICE_MATCH"
"$D" 2>/dev/null || fail "run after the bad voice match"
[ "$(tail -1 "$SENT")" = '{"n":"voice-held"}' ] || fail "line not delivered once the voice match was fixed"

# 17. --preview prints the rendered message and does not send or move the cursor
printf '[${n}]' > "$RULES/templates/preview.tmpl"
echo '[{"when": "kind=\"preview\"", "action": "render", "template": "preview.tmpl"}]' > "$RULES/rules.json"
alert_emit '{"kind":"preview","n":"p"}'
sent_before=$(wc -l < "$SENT")
cp "$T/.alert-dispatch.state" "$T/state.before"
ALERT_RULES="$RULES/rules.json" "$D" --preview '{"kind":"preview","n":"p"}' > "$T/preview.out" || fail "preview exit"
cat > "$T/preview.want" <<'EOF'
rule: 1  when: kind="preview"
action: render
---
[p]
EOF
cmp -s "$T/preview.out" "$T/preview.want" || fail "preview output"
cmp -s "$T/.alert-dispatch.state" "$T/state.before" || fail "preview moved the cursor"
[ "$(wc -l < "$SENT")" -eq "$sent_before" ] || fail "preview wrote the sent log"
echo '[{"action":"render","template":"no-such-preview.tmpl"}]' > "$RULES/rules.json"
if ALERT_RULES="$RULES/rules.json" "$D" --preview '{"n":1}' > "$T/preview.bad" 2>"$T/preview.err"; then
  fail "preview accepted bad rules"
fi
[ ! -s "$T/preview.bad" ] || fail "preview printed despite bad rules"
[ -s "$T/preview.err" ] || fail "preview config error was silent"
cmp -s "$T/.alert-dispatch.state" "$T/state.before" || fail "preview moved the cursor on config error"

# 18. channel instances: a rule with "to" sends only to those ids, the file
#     channel included; an alert no rule picks goes to every channel; a rule
#     naming an id ALERT_CHANNEL lacks is a config error that leaves the cursor
I="$T/inst"; mkdir -p "$I"
echo '[{"when": "kind=\"db\"", "action": "raw", "to": [3]}]' > "$RULES/rules.json"
: > "$SENT"
alert_emit '{"kind":"db","n":"i1"}'
alert_emit '{"kind":"web","n":"i2"}'
ALERT_RULES="$RULES/rules.json" ALERT_CHANNEL=file:1,exec:2,exec:3 ALERT_SENT_LOG_1="$SENT" \
  ALERT_EXEC_COMMAND_2="cat >> '$I/two'; echo >> '$I/two'" \
  ALERT_EXEC_COMMAND_3="cat >> '$I/three'; echo >> '$I/three'" "$D" 2>/dev/null || fail "instances run"
grep -q '"n":"i1"' "$I/two" && fail "rule to [3] reached exec:2"
grep -q '"n":"i1"' "$I/three" || fail "rule to [3] missed exec:3"
grep -q '"n":"i2"' "$I/two" && grep -q '"n":"i2"' "$I/three" || fail "unmatched alert not sent to every instance"
grep -q '"n":"i1"' "$SENT" && fail "file:1 recorded an alert routed elsewhere"
grep -q '"n":"i2"' "$SENT" || fail "file:1 missed the unmatched alert"
echo '[{"action": "raw", "to": [9]}]' > "$RULES/rules.json"
alert_emit '{"n":"i3"}'
cp "$T/.alert-dispatch.state" "$T/state.before"
if ALERT_RULES="$RULES/rules.json" ALERT_CHANNEL=file:1 ALERT_SENT_LOG_1="$SENT" "$D" 2>/dev/null; then
  fail "rule to a missing channel id accepted"
fi
cmp -s "$T/.alert-dispatch.state" "$T/state.before" || fail "cursor moved on a missing channel id"

# 19. ALERT_AGGREGATES counts matching lines into one derived alert.
#     Its own alerts file and cursor: case 18 leaves a line unsent on purpose.
A="$T/agg"; mkdir -p "$A"
AGGS="$A/aggregates.json"
echo '[{"type":"window_burst","name":"burst","when":"kind=\"f\"","threshold":3,"original":"drop"}]' > "$AGGS"
ALERTS_FILE="$A/alerts.ndjson" ALERT_STATE_FILE="$A/state" ALERT_SENT_LOG="$A/sent.log" alert_emit '{"ts":"2026-12-04T05:00:00Z","kind":"f","n":1}'
ALERTS_FILE="$A/alerts.ndjson" alert_emit '{"ts":"2026-12-04T05:01:00Z","kind":"f","n":2}'
ALERTS_FILE="$A/alerts.ndjson" alert_emit '{"ts":"2026-12-04T05:02:00Z","kind":"f","n":3}'
ALERT_AGGREGATES="$AGGS" ALERTS_FILE="$A/alerts.ndjson" ALERT_STATE_FILE="$A/state" ALERT_SENT_LOG="$A/sent.log" "$D" 2>/dev/null || fail "run with aggregates"
[ "$(wc -l < "$A/sent.log")" -eq 1 ] || fail "count did not add exactly one line"
last=$(tail -1 "$A/sent.log")
printf '%s' "$last" | grep -q -F "$(printf '%s' '"kind":"agg_window_burst_alert"')" || fail "derived alert has no kind agg_window_burst_alert"
printf '%s' "$last" | grep -q -F "$(printf '%s' '"total":3')" || fail "derived alert has no total 3"

# 20. without ALERT_AGGREGATES the state file carries no aggregate key
ALERTS_FILE="$A/alerts.ndjson" alert_emit '{"kind":"f","n":4}'
ALERTS_FILE="$A/alerts.ndjson" ALERT_STATE_FILE="$A/state" ALERT_SENT_LOG="$A/sent.log" "$D" 2>/dev/null || fail "run without aggregates"
grep -q aggregate "$A/state" && fail "state file has aggregate without ALERT_AGGREGATES"

# 21. --replay prints what aggregation would do and touches neither the state file nor the sent log
printf '%s\n' '{"ts":"2026-12-04T05:00:00Z","kind":"f"}' '{"ts":"2026-12-04T05:01:00Z","kind":"f"}' > "$T/replay.ndjson"
cp "$T/.alert-dispatch.state" "$T/state.before"
cp "$SENT" "$T/sent.before"
ALERT_AGGREGATES="$AGGS" "$D" --replay "$T/replay.ndjson" > "$T/replay.out" || fail "replay exit"
cmp -s "$T/.alert-dispatch.state" "$T/state.before" || fail "replay changed the state file"
cmp -s "$SENT" "$T/sent.before" || fail "replay changed the sent log"
grep -q '2 line(s), 0 kept, 2 dropped, 0 derived' "$T/replay.out" || fail "replay output"

echo "all tests passed"
