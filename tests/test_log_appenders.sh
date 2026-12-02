#!/bin/sh
# Logback and Log4j2 AlertAppender, configured from logback.xml / log4j2.xml only.
# Downloads pinned jars from Maven Central into a cache outside the repo and checks their SHA-256.
# Run: sh tests/test_log_appenders.sh
set -eu
ROOT=$(cd "$(dirname "$0")/.." && pwd)
CACHE=${ALERT_TEST_CACHE:-$HOME/.cache/standeside-alert-test}
MAVEN=${ALERT_TEST_MAVEN:-https://repo1.maven.org/maven2}
T=$(mktemp -d); trap 'rm -rf "$T"' EXIT
fail() { echo "FAIL: $*" >&2; exit 1; }

# group/artifact/version  sha256
JARS="
ch/qos/logback/logback-classic/1.6.7 23c22387c0cec7ef3a8fe75fc9a443b87a9c88a57b30d441f92f20a843626ad8
ch/qos/logback/logback-core/1.6.7 1762e3b6cb3af6931ae6a9fcec05fb1176c044993e7cb423a365d842fd49e4f8
org/slf4j/slf4j-api/2.0.19 e91ff6d720609e7a194ffe758c3ed5c84e798617ae07b0a0f6a4fe229741b4bb
org/apache/logging/log4j/log4j-api/2.26.1 f1810a4704ccce019d02bba029dc02a4f2ac0c997f647b465e7d409c1927f822
org/apache/logging/log4j/log4j-core/2.26.1 2ec8c3bf5a6d7c89be8620116a2fc973f7dda1ad0261ad393c4d4726edfd3dcb
"

sha256() { if command -v sha256sum >/dev/null 2>&1; then sha256sum "$1"; else shasum -a 256 "$1"; fi | cut -d' ' -f1; }

# jar <artifact>: path of the verified jar in the cache, downloading it first if needed
jar() {
    line=$(echo "$JARS" | grep "/$1/") || fail "no pinned jar for $1"
    gav=${line% *}; want=${line#* }
    ver=${gav##*/}; f="$CACHE/$1-$ver.jar"
    if [ ! -f "$f" ] || [ "$(sha256 "$f")" != "$want" ]; then
        mkdir -p "$CACHE"
        curl -fsSL -o "$f.part" "$MAVEN/$gav/$1-$ver.jar" || fail "download $1-$ver"
        got=$(sha256 "$f.part")
        [ "$got" = "$want" ] || { rm -f "$f.part"; fail "$1-$ver.jar sha256 $got, expected $want"; }
        mv "$f.part" "$f"
    fi
    echo "$f"
}

JAVAC="javac --release 11 -Xlint:all -Werror"
export ALERT_SRC=logcheck

echo "== logback"
CP="$(jar logback-classic):$(jar logback-core):$(jar slf4j-api)"
mkdir -p "$T/lb/classes" "$T/lb/out"
$JAVAC -cp "$CP" -d "$T/lb/classes" "$ROOT/trigger/java/AlertWriter.java" "$ROOT/trigger/java/logback/AlertAppender.java" \
    "$ROOT/tests/java/LogAppenderCheck.java" "$ROOT/tests/java/logback/LogbackCheck.java"
java -Dtestdir="$T/lb/out" -Dlogback.configurationFile="$ROOT/tests/java/logback/logback.xml" \
    -cp "$T/lb/classes:$CP" LogbackCheck 2>"$T/lb/stderr" || { cat "$T/lb/stderr" >&2; fail "logback checks"; }

echo "== log4j2"
CP="$(jar log4j-core):$(jar log4j-api)"
mkdir -p "$T/l4/classes" "$T/l4/out"
# Log4j's PluginProcessor writes the plugin cache that lets log4j2.xml find <Alert> without the
# deprecated packages= attribute. Named explicitly because JDK 23+ no longer runs processors found
# on the classpath (a build would use -proc:full instead); this also skips log4j-core's GraalVM
# processor. -processing: that lint warns that processors do not "claim" the Plugin annotations.
$JAVAC -Xlint:-processing -processor org.apache.logging.log4j.core.config.plugins.processor.PluginProcessor -cp "$CP" -d "$T/l4/classes" "$ROOT/trigger/java/AlertWriter.java" "$ROOT/trigger/java/log4j2/AlertAppender.java" \
    "$ROOT/tests/java/LogAppenderCheck.java" "$ROOT/tests/java/log4j2/Log4j2Check.java"
[ -f "$T/l4/classes/META-INF/org/apache/logging/log4j/core/config/plugins/Log4j2Plugins.dat" ] || fail "no Log4j2 plugin cache generated"
java -Dtestdir="$T/l4/out" -Dlog4j2.configurationFile="$ROOT/tests/java/log4j2/log4j2.xml" \
    -cp "$T/l4/classes:$CP" Log4j2Check 2>"$T/l4/stderr" || { cat "$T/l4/stderr" >&2; fail "log4j2 checks"; }
# Log4j reports config problems (e.g. an unknown <Alert> element) on its status logger, not as exceptions.
if grep -v '^\[alert-writer\]' "$T/l4/stderr" | grep -q .; then cat "$T/l4/stderr" >&2; fail "log4j2 printed errors"; fi

echo "all log appender tests passed"
