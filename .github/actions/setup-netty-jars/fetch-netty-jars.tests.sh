#!/usr/bin/env bash
# fetch-netty-jars.tests.sh: self-contained hermetic tests for
# .github/actions/setup-netty-jars/fetch-netty-jars.sh and workflow wiring.
#
# Run:
#   bash .github/actions/setup-netty-jars/fetch-netty-jars.tests.sh
set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT="$(cd "$HERE/../../.." && pwd)"
SCRIPT="$HERE/fetch-netty-jars.sh"

TMP="$(mktemp -d)"
PIDS=()
cleanup() {
  for p in "${PIDS[@]:-}"; do
    kill "$p" 2>/dev/null || true
    wait "$p" 2>/dev/null || true
  done
  rm -rf "$TMP"
}
trap cleanup EXIT

PASS=0
FAIL=0
ok()   { PASS=$((PASS + 1)); echo "PASS: $1"; }
fail() { FAIL=$((FAIL + 1)); echo "FAIL: $1" >&2; [ -z "${2:-}" ] || echo "  $2" >&2; }

# Build a miniature 2-jar fixture manifest for fast hermetic HTTP tests.
FIX_DIR="$TMP/fixture-jars"
mkdir -p "$FIX_DIR"
printf 'netty-common-payload-v1\n' >"$FIX_DIR/netty-common-4.1.118.Final.jar"
printf 'netty-buffer-payload-v1\n' >"$FIX_DIR/netty-buffer-4.1.118.Final.jar"
(cd "$FIX_DIR" && sha256sum netty-common-4.1.118.Final.jar netty-buffer-4.1.118.Final.jar >"$TMP/FIX_SHA256SUMS")

# Sleep recorder stub so tests verify Retry-After delays without burning wall time.
SLEEP_STUB="$TMP/sleep-stub.sh"
cat <<'EOF' >"$SLEEP_STUB"
#!/usr/bin/env bash
printf '%s\n' "$1" >>"${TEST_SLEEP_LOG:?}"
EOF
chmod +x "$SLEEP_STUB"

# Local Python HTTP server supporting configurable 429 + Retry-After, persistent
# 429, redirect + Retry-After, huge Retry-After cap, or corrupt payload responses.
SERVER_PY="$TMP/server.py"
cat <<'EOF' >"$SERVER_PY"
import http.server, os, socketserver, sys, email.utils, time

port_file = sys.argv[1]
jar_dir = sys.argv[2]
log_file = sys.argv[3]
mode = sys.argv[4]  # ok | 429_once_delta | 429_once_huge | 429_once_date | always_429 | corrupt | redirect_then_429
seen = {}

class Handler(http.server.BaseHTTPRequestHandler):
    def log_message(self, fmt, *args):
        pass
    def do_GET(self):
        with open(log_file, "a") as f:
            f.write(self.path + "\n")
        if mode == "redirect_then_429" and not self.path.startswith("/final/"):
            self.send_response(302)
            self.send_header("Retry-After", "45")
            self.send_header("Location", "/final" + self.path)
            self.end_headers()
            return
        jar = os.path.basename(self.path)
        src = os.path.join(jar_dir, jar)
        if not os.path.isfile(src):
            self.send_response(404)
            self.end_headers()
            return
        n = seen.get(jar, 0) + 1
        seen[jar] = n
        if mode == "always_429":
            self.send_response(429)
            self.send_header("Retry-After", "3")
            self.end_headers()
            return
        if mode == "429_once_delta" and n == 1:
            self.send_response(429)
            self.send_header("Retry-After", "08")
            self.end_headers()
            return
        if mode == "429_once_huge" and n == 1:
            self.send_response(429)
            self.send_header("Retry-After", "999999")
            self.end_headers()
            return
        if mode == "redirect_then_429" and n == 1:
            self.send_response(429)
            self.end_headers()
            return
        if mode == "429_once_date" and n == 1:
            self.send_response(429)
            future = email.utils.formatdate(time.time() + 12, usegmt=True)
            self.send_header("Retry-After", future)
            self.end_headers()
            return
        if mode == "corrupt":
            body = b"corrupted-jar-bytes"
        else:
            with open(src, "rb") as jf:
                body = jf.read()
        self.send_response(200)
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

with socketserver.TCPServer(("127.0.0.1", 0), Handler) as srv:
    with open(port_file, "w") as pf:
        pf.write(str(srv.server_address[1]))
    srv.serve_forever()
EOF

LAST_PORT=""
start_server() {
  local name="$1" mode="$2"
  local pf="$TMP/${name}.port"
  local lf="$TMP/${name}.log"
  : >"$lf"
  python3 "$SERVER_PY" "$pf" "$FIX_DIR" "$lf" "$mode" </dev/null >/dev/null 2>&1 &
  PIDS+=($!)
  for _ in $(seq 1 50); do
    [ -s "$pf" ] && break
    sleep 0.05
  done
  [ -s "$pf" ] || { echo "server $name did not start" >&2; exit 1; }
  LAST_PORT="$(cat "$pf")"
}

# Case 1: pin outputs deterministic key + restore_prefix derived from SHA256SUMS content.
out1="$TMP/pin1.out"
out2="$TMP/pin2.out"
: >"$out1"
: >"$out2"
rc1=0
RUNNER_TEMP="$TMP/r1" GITHUB_OUTPUT="$out1" bash "$SCRIPT" pin >/dev/null || rc1=$?
cp "$HERE/SHA256SUMS" "$TMP/MOD_SHA256SUMS"
echo "# comment" >>"$TMP/MOD_SHA256SUMS"
rc2=0
RUNNER_TEMP="$TMP/r1" NETTY_SHA256SUMS="$TMP/MOD_SHA256SUMS" GITHUB_OUTPUT="$out2" bash "$SCRIPT" pin >/dev/null || rc2=$?
key1="$(sed -n 's/^key=//p' "$out1")"
pfx1="$(sed -n 's/^restore_prefix=//p' "$out1")"
key2="$(sed -n 's/^key=//p' "$out2")"
if [ "$rc1" -eq 0 ] && [ "$rc2" -eq 0 ] && [[ "$key1" == netty-jars-4.1.118.Final-* ]] && [ "$pfx1" = "${key1}-" ] && [ "$key1" != "$key2" ]; then
  ok "pin key and restore_prefix name version and change when SHA256SUMS changes"
else
  fail "pin key mismatch" "rc1=$rc1 rc2=$rc2 key1=$key1 pfx1=$pfx1 key2=$key2"
fi

# Case 2: valid cache hit makes ZERO HTTP requests, sets save=false, and exports KEPLOY_NETTY_CP.
start_server srv_hit ok; p_ok="$LAST_PORT"
d_hit="$TMP/cache-hit"
mkdir -p "$d_hit"
cp "$FIX_DIR"/*.jar "$d_hit/"
env_hit="$TMP/env_hit"
out_hit="$TMP/out_hit"
: >"$env_hit"
: >"$out_hit"
rc=0
RUNNER_TEMP="$TMP" NETTY_DIR="$d_hit" NETTY_SHA256SUMS="$TMP/FIX_SHA256SUMS" \
  NETTY_MAVEN_MIRRORS="http://127.0.0.1:${p_ok}" NETTY_CACHE_MATCHED_KEY="netty-jars-4.1.118.Final-test-1" \
  GITHUB_OUTPUT="$out_hit" GITHUB_ENV="$env_hit" bash "$SCRIPT" fetch >/dev/null || rc=$?
if [ "$rc" -eq 0 ] && [ ! -s "$TMP/srv_hit.log" ] && grep -qx "save=false" "$out_hit" &&
   grep -q "^KEPLOY_NETTY_CP=${d_hit}/netty-buffer-4.1.118.Final.jar:${d_hit}/netty-common-4.1.118.Final.jar$" "$env_hit" &&
   grep -q "^KEPLOY_NETTY_REQUIRED=1$" "$env_hit" && grep -q "^KEPLOY_DNS_CROSSNETNS_REQUIRED=1$" "$env_hit"; then
  ok "valid cache hit performs zero downloads, skips save, and exports classpath/flags"
else
  fail "valid cache hit behavior" "rc=$rc log=$(cat "$TMP/srv_hit.log") out=$(cat "$out_hit") env=$(cat "$env_hit")"
fi

# Case 3: cached SHA256SUMS listing a rogue jar is overwritten from checkout, rogue jar is pruned and absent from KEPLOY_NETTY_CP.
d_stray="$TMP/cache-stray"
mkdir -p "$d_stray"
cp "$FIX_DIR"/*.jar "$d_stray/"
printf 'unexpected-jar\n' >"$d_stray/rogue.jar"
(cd "$d_stray" && sha256sum netty-common-4.1.118.Final.jar netty-buffer-4.1.118.Final.jar rogue.jar >"$d_stray/SHA256SUMS")
env_stray="$TMP/env_stray"
out_stray="$TMP/out_stray"
: >"$env_stray"
: >"$out_stray"
rc=0
RUNNER_TEMP="$TMP" NETTY_DIR="$d_stray" NETTY_SHA256SUMS="$TMP/FIX_SHA256SUMS" \
  NETTY_MAVEN_MIRRORS="http://127.0.0.1:${p_ok}" NETTY_CACHE_MATCHED_KEY="netty-jars-4.1.118.Final-test-stray" \
  GITHUB_OUTPUT="$out_stray" GITHUB_ENV="$env_stray" bash "$SCRIPT" fetch >/dev/null 2>&1 || rc=$?
if [ "$rc" -eq 0 ] && [ ! -e "$d_stray/rogue.jar" ] && grep -qx "save=true" "$out_stray" &&
   ! grep -q "rogue.jar" "$env_stray" && ! grep -q "rogue.jar" "$d_stray/SHA256SUMS" && [ ! -s "$TMP/srv_hit.log" ]; then
  ok "cached SHA256SUMS listing rogue jar is overwritten, rogue jar pruned and excluded from KEPLOY_NETTY_CP"
else
  fail "poisoned cached SHA256SUMS + rogue jar pruning" "rc=$rc files=$(ls "$d_stray") out=$(cat "$out_stray") env=$(cat "$env_stray")"
fi

# Case 4: plain cache miss downloads verified JARs and emits save=true with a suffixed save_key.
start_server srv_miss ok; p_miss="$LAST_PORT"
d_miss="$TMP/plain-miss"
env_miss="$TMP/env_miss"
out_miss="$TMP/out_miss"
: >"$env_miss"
: >"$out_miss"
rc=0
RUNNER_TEMP="$TMP" NETTY_DIR="$d_miss" NETTY_SHA256SUMS="$TMP/FIX_SHA256SUMS" \
  NETTY_MAVEN_MIRRORS="http://127.0.0.1:${p_miss}" NETTY_CACHE_MATCHED_KEY="" \
  GITHUB_RUN_ID=777 GITHUB_RUN_ATTEMPT=1 GITHUB_OUTPUT="$out_miss" GITHUB_ENV="$env_miss" \
  bash "$SCRIPT" fetch >/dev/null 2>&1 || rc=$?
save_key_miss="$(sed -n 's/^save_key=//p' "$out_miss")"
if [ "$rc" -eq 0 ] && (cd "$d_miss" && sha256sum -c SHA256SUMS >/dev/null) &&
   [ "$(wc -l <"$TMP/srv_miss.log")" -eq 2 ] && grep -qx "save=true" "$out_miss" &&
   [[ "$save_key_miss" == netty-jars-4.1.118.Final-*-777-1-* ]]; then
  ok "plain cache miss downloads verified JARs and emits save=true with suffixed save_key"
else
  fail "plain cache miss save plan" "rc=$rc requests=$(wc -l <"$TMP/srv_miss.log") out=$(cat "$out_miss")"
fi

# Case 5: corrupt cache hit (including directory-shaped SHA256SUMS and directory-shaped JAR) heals cleanly.
start_server srv_heal ok; p_heal="$LAST_PORT"
d_heal="$TMP/cache-corrupt"
mkdir -p "$d_heal/SHA256SUMS" "$d_heal/netty-common-4.1.118.Final.jar"
printf 'nested\n' >"$d_heal/SHA256SUMS/junk"
printf 'nested\n' >"$d_heal/netty-common-4.1.118.Final.jar/junk"
cp "$FIX_DIR/netty-buffer-4.1.118.Final.jar" "$d_heal/"
env_heal="$TMP/env_heal"
out_heal="$TMP/out_heal"
: >"$env_heal"
: >"$out_heal"
rc=0
RUNNER_TEMP="$TMP" NETTY_DIR="$d_heal" NETTY_SHA256SUMS="$TMP/FIX_SHA256SUMS" \
  NETTY_MAVEN_MIRRORS="http://127.0.0.1:${p_heal}" NETTY_CACHE_MATCHED_KEY="netty-jars-4.1.118.Final-old" \
  GITHUB_RUN_ID=999 GITHUB_RUN_ATTEMPT=2 GITHUB_OUTPUT="$out_heal" GITHUB_ENV="$env_heal" \
  bash "$SCRIPT" fetch >/dev/null 2>&1 || rc=$?
save_key_heal="$(sed -n 's/^save_key=//p' "$out_heal")"
if [ "$rc" -eq 0 ] && (cd "$d_heal" && sha256sum -c SHA256SUMS >/dev/null) && [ "$(wc -l <"$TMP/srv_heal.log")" -eq 2 ] &&
   grep -qx "save=true" "$out_heal" && [[ "$save_key_heal" == netty-jars-4.1.118.Final-*-999-2-* ]]; then
  ok "corrupt and directory-shaped cache entries heal cleanly and emit suffixed save_key"
else
  fail "corrupt cache hit healing" "rc=$rc requests=$(wc -l <"$TMP/srv_heal.log") out=$(cat "$out_heal")"
fi

# Case 6: HTTP 429 with numeric Retry-After (including leading zero '08') honours Retry-After and succeeds.
start_server srv_429d 429_once_delta; p_429d="$LAST_PORT"
d_429d="$TMP/miss-429d"
env_429d="$TMP/env_429d"
sleep_429d="$TMP/sleep_429d"
: >"$env_429d"
: >"$sleep_429d"
rc=0
RUNNER_TEMP="$TMP" NETTY_DIR="$d_429d" NETTY_SHA256SUMS="$TMP/FIX_SHA256SUMS" \
  NETTY_MAVEN_MIRRORS="http://127.0.0.1:${p_429d}" NETTY_CACHE_MATCHED_KEY="" \
  NETTY_SLEEP_CMD="$SLEEP_STUB" TEST_SLEEP_LOG="$sleep_429d" \
  GITHUB_ENV="$env_429d" bash "$SCRIPT" fetch >/dev/null 2>&1 || rc=$?
if [ "$rc" -eq 0 ] && (cd "$d_429d" && sha256sum -c SHA256SUMS >/dev/null) && grep -qx "8" "$sleep_429d"; then
  ok "HTTP 429 delta-seconds Retry-After (08) is honoured and retry succeeds"
else
  fail "HTTP 429 delta-seconds Retry-After" "rc=$rc sleeps=$(cat "$sleep_429d")"
fi

# Case 7: HTTP 429 with huge Retry-After (999999) is capped to 60s.
start_server srv_429huge 429_once_huge; p_429huge="$LAST_PORT"
d_429huge="$TMP/miss-429huge"
env_429huge="$TMP/env_429huge"
sleep_429huge="$TMP/sleep_429huge"
: >"$env_429huge"
: >"$sleep_429huge"
rc=0
RUNNER_TEMP="$TMP" NETTY_DIR="$d_429huge" NETTY_SHA256SUMS="$TMP/FIX_SHA256SUMS" \
  NETTY_MAVEN_MIRRORS="http://127.0.0.1:${p_429huge}" NETTY_CACHE_MATCHED_KEY="" \
  NETTY_SLEEP_CMD="$SLEEP_STUB" TEST_SLEEP_LOG="$sleep_429huge" \
  GITHUB_ENV="$env_429huge" bash "$SCRIPT" fetch >/dev/null 2>&1 || rc=$?
if [ "$rc" -eq 0 ] && (cd "$d_429huge" && sha256sum -c SHA256SUMS >/dev/null) && grep -qx "60" "$sleep_429huge"; then
  ok "HTTP 429 Retry-After=999999 is capped to 60s"
else
  fail "HTTP 429 Retry-After cap" "rc=$rc sleeps=$(cat "$sleep_429huge")"
fi

# Case 8: 302 redirect carrying Retry-After: 45 followed by 429 without Retry-After uses backoff, not stale redirect header.
start_server srv_redir redirect_then_429; p_redir="$LAST_PORT"
d_redir="$TMP/miss-redir"
env_redir="$TMP/env_redir"
sleep_redir="$TMP/sleep_redir"
: >"$env_redir"
: >"$sleep_redir"
rc=0
RUNNER_TEMP="$TMP" NETTY_DIR="$d_redir" NETTY_SHA256SUMS="$TMP/FIX_SHA256SUMS" \
  NETTY_MAVEN_MIRRORS="http://127.0.0.1:${p_redir}" NETTY_CACHE_MATCHED_KEY="" \
  NETTY_BASE_BACKOFF_SECS=2 NETTY_SLEEP_CMD="$SLEEP_STUB" TEST_SLEEP_LOG="$sleep_redir" \
  GITHUB_ENV="$env_redir" bash "$SCRIPT" fetch >/dev/null 2>&1 || rc=$?
if [ "$rc" -eq 0 ] && (cd "$d_redir" && sha256sum -c SHA256SUMS >/dev/null) && grep -qx "2" "$sleep_redir" && ! grep -qx "45" "$sleep_redir"; then
  ok "Retry-After from an earlier redirect hop is ignored on the final 429 response"
else
  fail "redirect Retry-After isolation" "rc=$rc sleeps=$(cat "$sleep_redir")"
fi

# Case 9: HTTP 429 with HTTP-date Retry-After header honours Retry-After and succeeds.
start_server srv_429dt 429_once_date; p_429dt="$LAST_PORT"
d_429dt="$TMP/miss-429dt"
env_429dt="$TMP/env_429dt"
sleep_429dt="$TMP/sleep_429dt"
: >"$env_429dt"
: >"$sleep_429dt"
rc=0
RUNNER_TEMP="$TMP" NETTY_DIR="$d_429dt" NETTY_SHA256SUMS="$TMP/FIX_SHA256SUMS" \
  NETTY_MAVEN_MIRRORS="http://127.0.0.1:${p_429dt}" NETTY_CACHE_MATCHED_KEY="" \
  NETTY_SLEEP_CMD="$SLEEP_STUB" TEST_SLEEP_LOG="$sleep_429dt" \
  GITHUB_ENV="$env_429dt" bash "$SCRIPT" fetch >/dev/null 2>&1 || rc=$?
first_sleep="$(head -n 1 "$sleep_429dt" || true)"
if [ "$rc" -eq 0 ] && (cd "$d_429dt" && sha256sum -c SHA256SUMS >/dev/null) && [ -n "$first_sleep" ] && [ "$first_sleep" -ge 5 ] && [ "$first_sleep" -le 15 ]; then
  ok "HTTP 429 HTTP-date Retry-After is parsed and honoured (sleep=${first_sleep}s)"
else
  fail "HTTP 429 HTTP-date Retry-After" "rc=$rc sleeps=$(cat "$sleep_429dt")"
fi

# Case 10: persistent 429 on primary mirror rotates to secondary mirror and succeeds.
start_server srv_always429 always_429; p_bad="$LAST_PORT"
start_server srv_mirror2 ok; p_good="$LAST_PORT"
d_mir="$TMP/miss-mirror"
env_mir="$TMP/env_mir"
sleep_mir="$TMP/sleep_mir"
: >"$env_mir"
: >"$sleep_mir"
rc=0
RUNNER_TEMP="$TMP" NETTY_DIR="$d_mir" NETTY_SHA256SUMS="$TMP/FIX_SHA256SUMS" \
  NETTY_MAVEN_MIRRORS="http://127.0.0.1:${p_bad} http://127.0.0.1:${p_good}" \
  NETTY_CACHE_MATCHED_KEY="" NETTY_SLEEP_CMD="$SLEEP_STUB" TEST_SLEEP_LOG="$sleep_mir" \
  GITHUB_ENV="$env_mir" bash "$SCRIPT" fetch >/dev/null 2>&1 || rc=$?
if [ "$rc" -eq 0 ] && (cd "$d_mir" && sha256sum -c SHA256SUMS >/dev/null) && [ -s "$TMP/srv_always429.log" ] && [ -s "$TMP/srv_mirror2.log" ]; then
  ok "persistent 429 on mirror 1 falls back to mirror 2 and verifies sha256"
else
  fail "mirror fallback" "rc=$rc m1=$(wc -l <"$TMP/srv_always429.log") m2=$(wc -l <"$TMP/srv_mirror2.log")"
fi

# Case 11: corrupted/tampered payload from server fails closed and leaves no JAR behind.
start_server srv_corrupt corrupt; p_corrupt="$LAST_PORT"
d_corrupt="$TMP/miss-corrupt"
env_corrupt="$TMP/env_corrupt"
sleep_corrupt="$TMP/sleep_corrupt"
: >"$env_corrupt"
: >"$sleep_corrupt"
rc=0
RUNNER_TEMP="$TMP" NETTY_DIR="$d_corrupt" NETTY_SHA256SUMS="$TMP/FIX_SHA256SUMS" \
  NETTY_MAVEN_MIRRORS="http://127.0.0.1:${p_corrupt}" NETTY_MAX_ATTEMPTS=2 \
  NETTY_CACHE_MATCHED_KEY="" NETTY_SLEEP_CMD="$SLEEP_STUB" TEST_SLEEP_LOG="$sleep_corrupt" \
  GITHUB_ENV="$env_corrupt" bash "$SCRIPT" fetch >/dev/null 2>&1 || rc=$?
leftover="$(find "$d_corrupt" -maxdepth 1 \( -name '*.jar' -o -name '*.part' \) 2>/dev/null || true)"
if [ "$rc" -ne 0 ] && [ -z "$leftover" ] && [ ! -s "$env_corrupt" ]; then
  ok "corrupted download fails closed with no leftover jar/part files"
else
  fail "corrupted download fail-closed" "rc=$rc leftover=$leftover env=$(cat "$env_corrupt")"
fi

# Case 12: no OSS workflow curls Maven Central, maven2, or *.jar URLs directly outside setup-netty-jars.
direct_maven="$(grep -rn -E 'repo1\.maven\.org|repo\.maven\.apache\.org|https?://[^[:space:]"'\'']*(maven2|\.jar([[:space:]"'\''/?#]|$))' "$ROOT/.github/workflows" || true)"
if [ -z "$direct_maven" ] && grep -q 'uses: \./\.github/actions/setup-netty-jars' "$ROOT/.github/workflows/mock_linux.yml"; then
  ok "zero direct Maven/maven2/*.jar URLs in .github/workflows and mock_linux.yml uses setup-netty-jars"
else
  fail "workflow wiring check" "direct_maven=$direct_maven"
fi

echo "fetch-netty-jars.tests.sh: ${PASS} passed, ${FAIL} failed"
[ "$FAIL" -eq 0 ]
