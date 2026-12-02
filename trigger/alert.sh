#!/bin/sh
# alert.sh — writer-side helper. Source it, then call alert_emit '<one-line JSON>'.
#
#   . ~/standeside-alert/trigger/alert.sh
#   alert_emit '{"ts":"2026-10-09T08:00:00Z","src":"my-app","kind":"verify_failed","file":"x"}'
#   alert_emit_simple my-app verify_failed "x checksum mismatch"
#
# Guarantee: these functions never affect the calling script. They always return 0, so
# they are safe under `set -e`; they read no unset variables, so they are safe under
# `set -u`; and alert_emit_simple runs in a subshell, so it never changes the caller's
# variables. If the alert cannot be written it is dropped with one line on stderr.
#
# One line == one write(2) in O_APPEND mode, so concurrent writers never interleave.
# Path: ALERTS_FILE, default /var/log/alerts/alerts.ndjson.
# For a command instead of a function, use trigger/alert-emit '<json>'.

ALERTS_FILE="${ALERTS_FILE:-/var/log/alerts/alerts.ndjson}"

alert_emit() {
    if [ "$#" -ne 1 ]; then
        { echo "alert_emit: expects exactly one argument (a one-line JSON object); alert dropped" >&2; } 2>/dev/null || :
        return 0
    fi
    case "$1" in
        *"
"*)
            { echo "alert_emit: argument contains a newline; alert dropped" >&2; } 2>/dev/null || :
            return 0
            ;;
    esac
    { printf '%s\n' "$1" >> "${ALERTS_FILE:-/var/log/alerts/alerts.ndjson}"; } 2>/dev/null \
        || { echo "alert_emit: cannot write ${ALERTS_FILE:-/var/log/alerts/alerts.ndjson}; alert dropped" >&2; } 2>/dev/null \
        || :
    return 0
}

# Build a minimal object from src, kind and an optional message, with ts and host filled in.
# Only quotes and backslashes are escaped; for messages with newlines or control characters
# build the JSON with a real tool (jq -c ...) and pass it to alert_emit.
# The body is a subshell ( ... ): its variables and set options never leak into the caller.
alert_emit_simple() (
    set +e +u
    _esc() { printf '%s' "$1" | sed 's/\\/\\\\/g; s/"/\\"/g' 2>/dev/null; }
    _ts=$(date -u +%Y-%m-%dT%H:%M:%SZ 2>/dev/null)
    _host=$(hostname 2>/dev/null || uname -n 2>/dev/null)
    alert_emit "{\"ts\":\"$_ts\",\"src\":\"$(_esc "${1:-}")\",\"kind\":\"$(_esc "${2:-unknown}")\",\"msg\":\"$(_esc "${3:-}")\",\"host\":\"$(_esc "$_host")\"}"
    exit 0
)
