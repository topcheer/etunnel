#!/usr/bin/env bash
# Edge liveness probe (PROTOCOL.md 3a) for sdks/android (Kotlin + OkHttp3),
# against the shared fake-edge fixture. Cases 1-4 of
# sdks/testtools/EDGE_PROBE.md run as the pure-JVM JUnit class
# src/test/kotlin/EtunnelEdgeProbeTest.kt (EDGE_WS/EDGE_CTRL/EDGE_HITS from
# edge-common.sh; the same class is skipped by a plain `./gradlew build`).
# Offline only (127.0.0.1): needs go (builds sdks/testtools/wssserver) and
# kotlinc + the Gradle-cached OkHttp / okio / kotlin-stdlib / junit jars; with
# no kotlinc it falls back to `./gradlew --offline test` (needs an Android SDK).
set -u
cd "$(dirname "$0")"
. ../../testtools/edge-common.sh   # edge_start/edge_stop are cwd-independent
cd ..                              # sdks/android: source paths below are relative to it
edge_start
# edge_stop kills the fixture's subshell only; kill the wssserver child too, or
# every run leaks a listener process.
trap 'pkill -P "${EDGE_PID:-0}" 2>/dev/null; edge_stop' EXIT
export EDGE_WS EDGE_URL EDGE_CTRL EDGE_HITS

FAIL=0
final() { # final <exit code of the test run> <log with PASS lines>
  local rc=$1 log=$2 n
  n=$(grep -c 'PASS: edge probe case ' "$log" 2>/dev/null || echo 0)
  if [ "$rc" -eq 0 ] && [ "$n" -eq 4 ]; then
    echo "PASS: sdks/android edge probe: kotlinc compile gate + cases 1-4 ($n/4)"
  else
    echo "FAIL: sdks/android edge probe: test exit=$rc, PASS cases=$n/4"
    FAIL=1
  fi
}

G="$HOME/.gradle/caches/modules-2/files-2.1"
jar() { find "$G/$1" -name "$2" 2>/dev/null | head -1; }
OKHTTP=$(jar com.squareup.okhttp3/okhttp/4.12.0 'okhttp-4.12.0.jar')
OKIO=$(jar com.squareup.okio/okio-jvm/3.6.0 'okio-jvm-3.6.0.jar')
JUNIT=$(jar junit/junit/4.13.2 'junit-4.13.2.jar')
HAMCREST=$(jar org.hamcrest/hamcrest-core/1.3 'hamcrest-core-1.3.jar')
STDLIB=$(jar org.jetbrains.kotlin/kotlin-stdlib/2.1.0 'kotlin-stdlib-2.1.0.jar')
KOTLINC_BIN=$(command -v kotlinc 2>/dev/null || true)
if [ -n "$KOTLINC_BIN" ]; then
  KHOME=$(cd "$(dirname "$(readlink -f "$KOTLINC_BIN")")/.." 2>/dev/null && pwd)
  STDLIB=$(find "$KHOME" -name kotlin-stdlib.jar 2>/dev/null | head -1)
fi
echo "jars: okhttp=${OKHTTP:+ok} okio=${OKIO:+ok} junit=${JUNIT:+ok} hamcrest=${HAMCREST:+ok} stdlib=${STDLIB:+ok} kotlinc=${KOTLINC_BIN:+ok}"

if [ -n "$KOTLINC_BIN" ] && [ -n "$OKHTTP" ] && [ -n "$OKIO" ] && [ -n "$JUNIT" ] && [ -n "$HAMCREST" ] && [ -n "$STDLIB" ]; then
  OUT=$(mktemp -d /tmp/et-android-edge.XXXXXX)
  echo "== compile gate: kotlinc src/main/kotlin/Etunnel.kt (okhttp 4.12.0) =="
  if ! kotlinc -classpath "$OKHTTP:$OKIO" -jvm-target 17 -nowarn src/main/kotlin/Etunnel.kt -d "$OUT/main"; then
    echo "FAIL: kotlinc cannot compile Etunnel.kt"; exit 1
  fi
  echo "PASS: kotlinc compiles src/main/kotlin/Etunnel.kt"
  echo "== compile src/test/kotlin/EtunnelEdgeProbeTest.kt =="
  # -Xfriend-paths mirrors Gradle's test <- main association: `internal` SDK
  # members are visible to the test, exactly as in `./gradlew test`.
  if ! kotlinc -classpath "$OUT/main:$OKHTTP:$OKIO:$JUNIT:$HAMCREST:$STDLIB" -Xfriend-paths="$OUT/main" \
      -jvm-target 17 -nowarn src/test/kotlin/EtunnelEdgeProbeTest.kt -d "$OUT/test"; then
    echo "FAIL: kotlinc cannot compile EtunnelEdgeProbeTest.kt"; exit 1
  fi
  echo "== run EtunnelEdgeProbeTest (JUnitCore, fixture $EDGE_URL) =="
  java -cp "$OUT/main:$OUT/test:$OKHTTP:$OKIO:$JUNIT:$HAMCREST:$STDLIB" \
      org.junit.runner.JUnitCore dev.ggcode.etunnel.EtunnelEdgeProbeTest > "$OUT/run.log" 2>&1
  rc=$?
  grep -E '^(PASS|FAIL|OK \(|Tests run|FAILURES|[0-9]+\) )' "$OUT/run.log" || true
  final "$rc" "$OUT/run.log"
elif [ -x ./gradlew ]; then
  echo "== no kotlinc/jar path: falling back to ./gradlew --offline test (needs an Android SDK) =="
  ./gradlew --offline --no-daemon -q test --tests dev.ggcode.etunnel.EtunnelEdgeProbeTest
  rc=$?
  XML=build/test-results/test/TEST-dev.ggcode.etunnel.EtunnelEdgeProbeTest.xml
  [ -f "$XML" ] && sed -n 's/.*\(PASS: edge probe case [^<]*\).*/\1/p' "$XML"
  final "$rc" "$XML"
else
  echo "FAIL: no Kotlin toolchain (kotlinc + Gradle-cached jars, or ./gradlew + Android SDK)"
  exit 1
fi
exit "$FAIL"
