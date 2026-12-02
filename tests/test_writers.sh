#!/bin/sh
# Every alert writer (Java, Python, shell, Go, Node.js, the alert CLI, the logging-framework
# appenders), plus a mixed multi-process run read back by the dispatcher.
# Run: sh tests/test_writers.sh
# The Logback/Log4j2 part downloads pinned jars once (see tests/test_log_appenders.sh);
# SKIP_LOG_APPENDERS=1 skips it when offline.
set -eu
ROOT=$(cd "$(dirname "$0")/.." && pwd)
T=$(mktemp -d); trap 'rm -rf "$T"' EXIT
PY="$ROOT/.venv/bin/python"; [ -x "$PY" ] || PY=python3
fail() { echo "FAIL: $*" >&2; exit 1; }
# quiet CMD...: run it, print only its last line, or everything and fail if it fails.
quiet() { "$@" > "$T/out" 2>&1 || { cat "$T/out" >&2; fail "$*"; }; tail -1 "$T/out"; }

echo "== python"
quiet "$PY" "$ROOT/tests/test_alert_writer.py"
quiet "$PY" "$ROOT/tests/test_alert_logging.py"

echo "== shell"
sh "$ROOT/tests/test_shell_writer.sh"

echo "== java"
mkdir -p "$T/classes"
javac --release 11 -Xlint:all -Werror -d "$T/classes" \
    "$ROOT/trigger/java/AlertWriter.java" "$ROOT/tests/java/AlertWriterCheck.java"
mkdir "$T/basic"
env -u HOSTNAME -u ALERT_HOST java -Dmode=nohost -cp "$T/classes" AlertWriterCheck basic "$T/basic" 2>/dev/null
t0=$("$PY" -c 'import time;print(time.time())')
java -cp "$T/classes" AlertWriterCheck exit /nonexistent-dir/alerts.ndjson 2>/dev/null
"$PY" -c "import sys,time; d=time.time()-$t0; print(f'java exit while unwritable: {d:.2f}s'); sys.exit(0 if d < 1.5 else 1)" || fail "JVM exit delayed by unwritable alert file"

echo "== go library and alert CLI"
(cd "$ROOT" && quiet go test -count=1 ./trigger/go/... ./cmd/alert/...)
ALERT="$T/alert"; (cd "$ROOT" && go build -o "$ALERT" ./cmd/alert)

echo "== node"
quiet node --test "$ROOT/trigger/node/alert-writer.test.js"
# Newer Node prints "ℹ fail 0" (spec reporter); Node 20 prints "# fail 0" (TAP) when not on a terminal.
grep -qE '^(ℹ|#) fail 0$' "$T/out" || fail "node tests"

echo "== logback / log4j2 appenders"
if [ "${SKIP_LOG_APPENDERS:-0}" = 1 ]; then echo "skipped"; else quiet sh "$ROOT/tests/test_log_appenders.sh"; fi

echo "== mixed: 4 JVMs + 4 Python + 2 Node.js processes + shell + alert CLI, same file"
export ALERTS_FILE="$T/alerts.ndjson" ALERT_CHANNEL=file
N=500
for i in 1 2 3 4; do java -cp "$T/classes" AlertWriterCheck load "$ALERTS_FILE" "java$i" $N & done
for i in 1 2 3 4; do
  PYTHONPATH="$ROOT/trigger/python" "$PY" -c "
import sys, threading, alert_writer
w = alert_writer.AlertWriter(src='py$i')
pad = 'x' * 3000
def run(t):
    for i in range($N):
        while not w.emit('load', t=t, i=i, pad=pad): pass
ts = [threading.Thread(target=run, args=(t,)) for t in range(4)]
[t.start() for t in ts]; [t.join() for t in ts]
" &
done
for i in 1 2; do
  node -e "
const a = require('$ROOT/trigger/node/alert-writer.js');
const w = new a.AlertWriter({ src: 'node$i' });
const pad = 'x'.repeat(3000);
(async () => {
  for (let t = 0; t < 4; t++)
    for (let i = 0; i < $N; i++)
      while (!w.emit('load', { t, i, pad })) await new Promise(r => setTimeout(r, 1));
  await w.flush(30000);
})();
" &
done
( . "$ROOT/trigger/alert.sh"; i=0; while [ $i -lt $N ]; do alert_emit "{\"src\":\"sh\",\"t\":0,\"i\":$i}"; i=$((i+1)); done ) &
( i=0; while [ $i -lt 100 ]; do "$ALERT" emit --src cli load t:=0 i:=$i; i=$((i+1)); done ) &
wait
EXPECT=$((10 * 4 * N + N + 100))
"$PY" - "$ALERTS_FILE" $EXPECT <<'PY'
import json, sys
path, expect = sys.argv[1], int(sys.argv[2])
recs = [json.loads(l) for l in open(path, encoding="utf-8")]
assert len(recs) == expect, (len(recs), expect)
assert len({(r["src"], r["t"], r["i"]) for r in recs}) == expect, "duplicates"
print(f"{len(recs)} lines, all valid JSON, no duplicates")
PY

echo "== dispatcher reads them all"
D=${ALERT_DISPATCH:-}
if [ -z "$D" ]; then D="$T/alert-dispatch"; (cd "$ROOT" && go build -o "$D" ./cmd/alert-dispatch); fi
"$D" 2>/dev/null || true
while [ "$(wc -l < "$T/alerts-sent.log")" -lt $EXPECT ]; do ALERT_BATCH_MAX=100000 "$D" 2>/dev/null; done
cmp "$ALERTS_FILE" "$T/alerts-sent.log" || fail "dispatcher output differs from alert file"
echo "all writer tests passed"
