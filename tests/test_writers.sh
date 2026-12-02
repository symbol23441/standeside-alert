#!/bin/sh
# Java and Python alert writers, plus a mixed multi-process run read back by the dispatcher.
# Run: sh tests/test_writers.sh
set -eu
ROOT=$(cd "$(dirname "$0")/.." && pwd)
T=$(mktemp -d); trap 'rm -rf "$T"' EXIT
PY="$ROOT/.venv/bin/python"; [ -x "$PY" ] || PY=python3
fail() { echo "FAIL: $*" >&2; exit 1; }

echo "== python"
"$PY" "$ROOT/tests/test_alert_writer.py" 2>&1 | tail -1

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

echo "== mixed: 4 JVMs + 4 Python processes + shell, same file"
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
( . "$ROOT/trigger/alert.sh"; i=0; while [ $i -lt $N ]; do alert_emit "{\"src\":\"sh\",\"t\":0,\"i\":$i}"; i=$((i+1)); done ) &
wait
EXPECT=$((8 * 4 * N + N))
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
