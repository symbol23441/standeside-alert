#!/bin/sh
# Shell writer must never affect the calling script. Run: sh tests/test_shell_writer.sh
set -u
ROOT=$(cd "$(dirname "$0")/.." && pwd)
T=$(mktemp -d); trap 'rm -rf "$T"' EXIT
fail() { echo "FAIL: $*" >&2; exit 1; }
SHELLS="sh"; for s in bash dash zsh; do command -v $s >/dev/null && SHELLS="$SHELLS $s"; done

for SH in $SHELLS; do
  # 1. set -e and set -u in the caller, unwritable file: script must run to the end
  out=$(ALERTS_FILE=/nonexistent-dir/a $SH -c "set -eu; . '$ROOT/trigger/alert.sh'; alert_emit '{\"a\":1}'; alert_emit; alert_emit 'x' 'y'; alert_emit_simple; alert_emit_simple s k m; echo reached" 2>/dev/null)
  [ "$out" = reached ] || fail "$SH: caller with set -eu did not reach the end"

  # 2. caller variables survive alert_emit_simple
  out=$(ALERTS_FILE=$T/b $SH -c "_src=mine; _ts=mine; _host=mine; . '$ROOT/trigger/alert.sh'; alert_emit_simple s k m; echo \"\$_src \$_ts \$_host\"")
  [ "$out" = "mine mine mine" ] || fail "$SH: caller variables changed: $out"

  # 3. sourcing from a script that has positional arguments must not emit anything
  rm -f "$T/c"
  printf '. "%s/trigger/alert.sh"\necho sourced\n' "$ROOT" > "$T/caller.sh"
  out=$(ALERTS_FILE=$T/c $SH "$T/caller.sh" '{"stray":1}' other)
  [ "$out" = sourced ] || fail "$SH: sourcing failed"
  [ ! -s "$T/c" ] || fail "$SH: sourcing with arguments wrote an alert: $(cat "$T/c")"

  # 4. normal path still writes valid JSON
  rm -f "$T/d"
  ALERTS_FILE=$T/d $SH -c ". '$ROOT/trigger/alert.sh'; alert_emit '{\"ok\":1}'; alert_emit_simple src kind 'say \"hi\" \\\\ there'"
  python3 -c "import json,sys; r=[json.loads(l) for l in open(sys.argv[1])]; assert len(r)==2 and r[1]['msg'].startswith('say \"hi\" '), r" "$T/d" \
    || fail "$SH: written lines invalid"
done

# 5. alert-emit command: exit 0 even when unwritable or misused
ALERTS_FILE=/nonexistent-dir/a "$ROOT/trigger/alert-emit" '{"a":1}' 2>/dev/null || fail "alert-emit exit != 0 when unwritable"
"$ROOT/trigger/alert-emit" 2>/dev/null || fail "alert-emit exit != 0 without args"
ALERTS_FILE=$T/e "$ROOT/trigger/alert-emit" '{"cli":1}' && grep -q '"cli":1' "$T/e" || fail "alert-emit did not write"

echo "shell writer ok ($SHELLS)"
