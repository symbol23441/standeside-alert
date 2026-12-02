#!/bin/sh
# exit-alert.sh <unit> — called by exit-alert@.service via OnFailure=.
set -u
unit=$1
. "$(dirname "$0")/../alert.sh"
# SYSTEMCTL_SCOPE is "--user" for the user-unit variant, empty for the system variant.
eval "$(systemctl ${SYSTEMCTL_SCOPE:-} show "$unit" -p Result -p ExecMainStatus -p ExecMainCode -p ExecMainExitTimestamp 2>/dev/null | sed "s/'//g; s/^\([A-Za-z]*\)=\(.*\)\$/_\1='\2'/")"
alert_emit "{\"ts\":\"$(date -u +%Y-%m-%dT%H:%M:%SZ)\",\"src\":\"exit-alert\",\"kind\":\"unit_failed\",\"unit\":\"$unit\",\"result\":\"${_Result:-unknown}\",\"exit_status\":\"${_ExecMainStatus:-}\",\"exit_code\":\"${_ExecMainCode:-}\",\"exit_time\":\"${_ExecMainExitTimestamp:-}\",\"host\":\"$(hostname)\"}"
